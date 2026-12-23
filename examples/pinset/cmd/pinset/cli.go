// Command pinset promotes one tested release across local Git mirrors.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/pinset"
	"example.com/pinset/internal/policy"
)

// Deps is the outside world of a command. main wires it to the adapters.
type Deps struct {
	Refs  pinset.Refs
	Log   pinset.Log
	Files pinset.Files
	// LoadSession returns the stored session; found is false when there is none.
	LoadSession func() (s domain.Session, found bool, err error)
	// CheckMirrors rejects one repository listed under two spellings.
	CheckMirrors func(m domain.Mirrors) error
}

// Exit codes. A script can tell a refused release from one that needs attention.
const (
	exitOK          = 0 // committed, or the command did what was asked
	exitError       = 1
	exitRolledBack  = 2
	exitInDoubt     = 3 // also an interrupted promotion: run recover
	exitQuarantined = 4
)

const usage = `usage: pinset <command> [flags]

  plan --target <oid> --manifest <file> [--ref refs/pinset/current] [--id <id>] <mirror>...
  promote            move every mirror, then publish the manifest
  recover            settle an interrupted promotion
  abort [--ack]      drop a planned session; --ack clears a quarantined one
  status             show the session and what each mirror holds now

Every command takes --json. Flags come before mirrors.
Exit codes: 0 ok, 1 error, 2 rolled back, 3 in doubt, 4 quarantined.
`

type command struct {
	name    string
	asJSON  bool
	event   domain.Event
	mirrors domain.Mirrors // plan only
}

func parse(args []string) (command, error) {
	cmd := command{name: "", asJSON: false, event: nil, mirrors: domain.Mirrors{Repos: [domain.MaxPins]string{}, Ref: "", N: 0}}
	if len(args) == 0 {
		return cmd, errors.New("no command")
	}
	cmd.name = args[0]
	if cmd.name == "help" || cmd.name == "-h" || cmd.name == "--help" {
		return cmd, flag.ErrHelp
	}
	flags := flag.NewFlagSet(cmd.name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	asJSON := flags.Bool("json", false, "")
	var target, manifest, ref, id *string
	var ack *bool
	switch cmd.name {
	case "plan":
		target = flags.String("target", "", "")
		manifest = flags.String("manifest", "", "")
		ref = flags.String("ref", "refs/pinset/current", "")
		id = flags.String("id", "", "")
	case "abort":
		ack = flags.Bool("ack", false, "")
	case "promote", "recover", "status":
	default:
		return cmd, fmt.Errorf("unknown command %q", cmd.name)
	}
	if err := flags.Parse(args[1:]); err != nil {
		cmd.asJSON = *asJSON
		return cmd, err
	}
	cmd.asJSON = *asJSON
	if cmd.name != "plan" && flags.NArg() > 0 {
		return cmd, fmt.Errorf("%s takes no arguments, got %q", cmd.name, flags.Arg(0))
	}
	switch cmd.name {
	case "plan":
		event, err := planEvent(*target, *manifest, *ref, *id, flags.Args())
		if err != nil {
			return cmd, err
		}
		cmd.event = event
		cmd.mirrors = event.Mirrors
	case "promote":
		cmd.event = domain.EvPromote{}
	case "recover":
		cmd.event = domain.EvRecover{}
	case "abort":
		cmd.event = domain.EvAbort{Acknowledge: *ack}
	case "status":
		cmd.event = domain.EvInspect{}
	}
	return cmd, nil
}

// planEvent turns what a person typed into a plan. Paths become absolute, so that the stored
// session does not depend on the directory of a later command.
func planEvent(target, manifest, ref, id string, mirrors []string) (domain.EvPlan, error) {
	e := domain.EvPlan{
		ID:      id,
		Mirrors: domain.Mirrors{Repos: [domain.MaxPins]string{}, Ref: ref, N: len(mirrors)},
		Target:  domain.OID(strings.ToLower(target)),
		Paths:   domain.Paths{Live: "", Staged: "", Backup: ""},
	}
	switch {
	case !fullOID(string(e.Target)):
		return e, errors.New("--target needs a full object id (40 or 64 hex digits)")
	case manifest == "":
		return e, errors.New("--manifest is required")
	case !strings.HasPrefix(ref, "refs/"):
		return e, errors.New("--ref must start with refs/")
	case len(mirrors) < 1 || len(mirrors) > domain.MaxPins:
		return e, fmt.Errorf("plan needs 1 to %d mirrors, got %d", domain.MaxPins, len(mirrors))
	}
	for i, mirror := range mirrors {
		if mirror == "" || strings.HasPrefix(mirror, "-") {
			return e, fmt.Errorf("%q is not a mirror (flags go before mirrors)", mirror)
		}
		path, err := filepath.Abs(mirror)
		if err != nil {
			return e, err
		}
		e.Mirrors.Repos[i] = path
	}
	live, err := filepath.Abs(manifest)
	if err != nil {
		return e, err
	}
	if e.ID == "" {
		e.ID = time.Now().UTC().Format("20060102-150405.000000000")
	}
	e.Paths = domain.Paths{Live: live, Staged: live + ".staged", Backup: live + "." + e.ID + ".bak"}
	return e, nil
}

func fullOID(text string) bool {
	if len(text) != 40 && len(text) != 64 {
		return false
	}
	return strings.Trim(text, "0123456789abcdef") == ""
}

// outcome is what a command has to show.
type outcome struct {
	session domain.Session
	heads   [domain.MaxPins]domain.Observed
	found   bool // there is a session to show
	note    string
	err     error
	code    int
}

// recorder keeps the refs that a command read, so that status shows what it judged.
type recorder struct {
	pinset.Refs
	heads [domain.MaxPins]domain.Observed
	read  bool
}

func (r *recorder) Observe(m domain.Mirrors) ([domain.MaxPins]domain.Observed, error) {
	heads, err := r.Refs.Observe(m)
	if err == nil {
		r.heads, r.read = heads, true
	}
	return heads, err
}

// Run executes one command and returns its exit code.
func Run(args []string, stdout, stderr io.Writer, deps Deps) int {
	cmd, err := parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return written(stdout, usage, exitOK)
	case err != nil && cmd.asJSON:
		return show(cmd, failed(err), stdout, stderr)
	case err != nil:
		return written(stderr, "pinset: "+err.Error()+"\n\n"+usage, exitError)
	}
	return show(cmd, execute(cmd, deps), stdout, stderr)
}

func failed(err error) outcome {
	return outcome{
		session: domain.Session{
			ID: "", State: domain.StateIdle, Cause: domain.CauseNone,
			Mirrors: domain.Mirrors{Repos: [domain.MaxPins]string{}, Ref: "", N: 0},
			Pins:    [domain.MaxPins]domain.Pin{}, Paths: domain.Paths{Live: "", Staged: "", Backup: ""},
			OldDigest: "", NewDigest: "",
		},
		heads: [domain.MaxPins]domain.Observed{},
		found: false,
		note:  "",
		err:   err,
		code:  exitError,
	}
}

func execute(cmd command, deps Deps) outcome {
	if deps.Refs == nil || deps.Log == nil || deps.Files == nil || deps.LoadSession == nil || deps.CheckMirrors == nil {
		return failed(errors.New("the adapters are not wired into this build"))
	}
	s, found, err := deps.LoadSession()
	if err != nil {
		return failed(fmt.Errorf("load session: %w", err))
	}
	out := failed(nil)
	out.code = exitOK
	if !found {
		switch cmd.name {
		case "status":
			return out
		case "plan":
			s = out.session
		default:
			return failed(errors.New("no session; run pinset plan first"))
		}
	}
	out.session, out.found = s, found

	mirrors := cmd.mirrors
	if cmd.name == "promote" {
		mirrors = s.Mirrors
	}
	// Recover must run even when a mirror cannot be opened: it then reports doubt.
	if cmd.name == "plan" || cmd.name == "promote" {
		if err := deps.CheckMirrors(mirrors); err != nil {
			out.err, out.code = err, exitError
			return out
		}
	}

	refs := &recorder{Refs: deps.Refs, heads: [domain.MaxPins]domain.Observed{}, read: false}
	next, err := pinset.Dispatch(s, cmd.event, refs, deps.Log, deps.Files)
	out.session, out.err, out.code = next, err, exitCode(next.State)
	out.found = found || err == nil
	if err != nil {
		out.code = exitError
	}
	switch {
	case cmd.name == "status" && refs.read:
		out.heads = refs.heads
	case cmd.name != "status" && err == nil:
		heads, oerr := deps.Refs.Observe(next.Mirrors)
		if oerr != nil {
			out.note = "the mirrors could not be read: " + oerr.Error()
		} else {
			out.heads = heads
		}
	}
	return out
}

func exitCode(state domain.PinState) int {
	switch state {
	case domain.StateIdle, domain.StatePlanned, domain.StateCommitted:
		return exitOK
	case domain.StateRolledBack:
		return exitRolledBack
	case domain.StateApplying, domain.StateVerifying, domain.StateReverting, domain.StateInDoubt:
		return exitInDoubt
	case domain.StateQuarantined:
		return exitQuarantined
	}
	return exitError
}

// nextStep tells a person what to run.
func nextStep(state domain.PinState) string {
	switch state {
	case domain.StatePlanned:
		return "pinset promote"
	case domain.StateApplying, domain.StateVerifying, domain.StateReverting, domain.StateInDoubt:
		return "pinset recover"
	case domain.StateQuarantined:
		return "check the mirrors and manifest by hand, then pinset abort --ack"
	case domain.StateIdle, domain.StateCommitted, domain.StateRolledBack:
		return ""
	}
	return ""
}

func describe(o outcome) string {
	switch {
	case o.err == nil:
		return ""
	case errors.Is(o.err, pinset.ErrState):
		return "not possible while the session is " + policy.StateName(o.session.State)
	case errors.Is(o.err, pinset.ErrNeedsAck):
		return o.err.Error() + " (--ack)"
	}
	return o.err.Error()
}

type mirrorJSON struct {
	Repo string `json:"repo"`
	At   string `json:"at"`
	Old  string `json:"old"`
	New  string `json:"new"`
	Now  string `json:"now"`
}

type outputJSON struct {
	Session string       `json:"session"`
	State   string       `json:"state"`
	Cause   string       `json:"cause"`
	Mixed   bool         `json:"mixed"`
	Mirrors []mirrorJSON `json:"mirrors"`
	Note    string       `json:"note"`
	Error   string       `json:"error"`
	Next    string       `json:"next"`
	Exit    int          `json:"exit"`
}

func encode(o outcome) (string, error) {
	doc := outputJSON{
		Session: o.session.ID,
		State:   policy.StateName(o.session.State),
		Cause:   policy.CauseName(o.session.Cause),
		Mixed:   policy.Mixed(o.session, o.heads),
		Mirrors: []mirrorJSON{},
		Note:    o.note,
		Error:   describe(o),
		Next:    nextStep(o.session.State),
		Exit:    o.code,
	}
	for i := 0; o.found && i < min(o.session.Mirrors.N, domain.MaxPins); i++ {
		pin, head, now := o.session.Pins[i], o.heads[i], ""
		if head.Readable {
			now = string(head.OID)
		}
		doc.Mirrors = append(doc.Mirrors, mirrorJSON{
			Repo: pin.Repo, At: policy.Standing(pin, head), Old: string(pin.Old), New: string(pin.New), Now: now,
		})
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	return string(raw) + "\n", err
}

// show prints the outcome. In text form the table goes to stdout and errors to stderr; a failed
// command shows no table, except status, whose table is the evidence.
func show(cmd command, o outcome, stdout, stderr io.Writer) int {
	if cmd.asJSON {
		text, err := encode(o)
		if err != nil {
			return written(stderr, "pinset: "+err.Error()+"\n", exitError)
		}
		return written(stdout, text, o.code)
	}
	var table, problems strings.Builder
	if o.found && (o.err == nil || cmd.name == "status") {
		table.WriteString(policy.Report(o.session, o.heads))
		if step := nextStep(o.session.State); step != "" {
			fmt.Fprintf(&table, "next: %s\n", step)
		}
	} else if o.err == nil {
		table.WriteString("no session\n")
	}
	if o.note != "" {
		fmt.Fprintf(&problems, "pinset: %s\n", o.note)
	}
	if o.err != nil {
		fmt.Fprintf(&problems, "pinset: %s\n", describe(o))
		if step := nextStep(o.session.State); o.found && step != "" && cmd.name != "status" {
			fmt.Fprintf(&problems, "next: %s\n", step)
		}
	}
	code := written(stdout, table.String(), o.code)
	return written(stderr, problems.String(), code)
}

// written prints text and keeps the exit code. Output that is lost turns success into an error,
// but it never hides that a session is rolled back, in doubt or quarantined.
func written(w io.Writer, text string, code int) int {
	if text == "" {
		return code
	}
	_, err := io.WriteString(w, text)
	if err != nil && code == exitOK {
		return exitError
	}
	return code
}
