package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
)

const (
	errMissingSubcommand = boardError("missing subcommand (expected: post, reply, list, read, status)")
	errUnknownSubcommand = boardError("unknown subcommand")
	errMultipleBodies    = boardError("specify only one of --body, --body-file, or --stdin")
	errMissingBody       = boardError("message body is required (use --body, --body-file, or --stdin)")
	errInvalidSince      = boardError("--since must be >= 0")
	errInvalidRootID     = boardError("--id must be > 0")
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		writeErrLine(stderr, errMissingSubcommand)
		return 2
	}

	globalDir := ""
	idx := 0
	for idx < len(args) {
		arg := args[idx]
		if arg == "--dir" || arg == "-dir" {
			if idx+1 >= len(args) {
				writeErrLine(stderr, errors.New("missing value for --dir"))
				return 2
			}
			globalDir = args[idx+1]
			idx += 2
			continue
		}
		if strings.HasPrefix(arg, "--dir=") {
			globalDir = strings.TrimPrefix(arg, "--dir=")
			idx++
			continue
		}
		if strings.HasPrefix(arg, "-dir=") {
			globalDir = strings.TrimPrefix(arg, "-dir=")
			idx++
			continue
		}
		break
	}
	if idx >= len(args) {
		writeErrLine(stderr, errMissingSubcommand)
		return 2
	}

	subcmd := args[idx]
	rest := args[idx+1:]

	var err error
	switch subcmd {
	case "post":
		err = cmdPost(rest, globalDir, stdin, stdout, stderr)
	case "reply":
		err = cmdReply(rest, globalDir, stdin, stdout, stderr)
	case "list":
		err = cmdList(rest, globalDir, stdout, stderr)
	case "read":
		err = cmdRead(rest, globalDir, stdout, stderr)
	case "status":
		err = cmdStatus(rest, globalDir, stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		err = fmt.Errorf("%w: %s", errUnknownSubcommand, subcmd)
	}

	if err != nil {
		writeErrLine(stderr, err)
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	writeOut(w, "Usage:\n")
	writeOut(w, "  board post   [--dir <dir>] --author <name> --topic <topic> --title <title> [--body <text> | --body-file <path> | --stdin]\n")
	writeOut(w, "  board reply  [--dir <dir>] --to <id> --author <name> [--body <text> | --body-file <path> | --stdin]\n")
	writeOut(w, "  board list   [--dir <dir>] [--topic <topic>]\n")
	writeOut(w, "  board read   [--dir <dir>] [--topic <topic>] [--id <root-id>] [--since <id>] [--compact]\n")
	writeOut(w, "  board status [--dir <dir>]\n")
}

func resolveDir(flagDir string) string {
	if strings.TrimSpace(flagDir) != "" {
		return strings.TrimSpace(flagDir)
	}
	if env := strings.TrimSpace(os.Getenv("BOARD_DIR")); env != "" {
		return env
	}
	return defaultDir
}

func cmdPost(args []string, globalDir string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", globalDir, "board directory (env: BOARD_DIR, default: .board)")
	author := fs.String("author", "", "author name")
	topic := fs.String("topic", "", "discussion topic")
	title := fs.String("title", "", "post title")
	body := fs.String("body", "", "message body text")
	bodyFile := fs.String("body-file", "", "path to file containing message body")
	useStdin := fs.Bool("stdin", false, "read message body from stdin")
	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedBody, err := readBody(fs, *body, *bodyFile, *useStdin, stdin)
	if err != nil {
		return err
	}

	store := NewStore(resolveDir(*dir))
	msg, err := store.Post(PostInput{
		Author: *author,
		Topic:  *topic,
		Title:  *title,
		Body:   resolvedBody,
	})
	if err != nil {
		return err
	}
	writeOutf(stdout, "POSTED #%d topic=%s author=%s title=%q\n", msg.ID, msg.Topic, msg.Author, msg.Title)
	return nil
}

func cmdReply(args []string, globalDir string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("reply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", globalDir, "board directory (env: BOARD_DIR, default: .board)")
	toID := fs.Int("to", 0, "parent post or reply ID")
	author := fs.String("author", "", "author name")
	body := fs.String("body", "", "message body text")
	bodyFile := fs.String("body-file", "", "path to file containing message body")
	useStdin := fs.Bool("stdin", false, "read message body from stdin")
	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedBody, err := readBody(fs, *body, *bodyFile, *useStdin, stdin)
	if err != nil {
		return err
	}

	store := NewStore(resolveDir(*dir))
	msg, err := store.Reply(ReplyInput{
		ParentID: *toID,
		Author:   *author,
		Body:     resolvedBody,
	})
	if err != nil {
		return err
	}
	writeOutf(stdout, "REPLIED #%d -> #%d topic=%s author=%s\n", msg.ID, msg.ParentID, msg.Topic, msg.Author)
	return nil
}

func cmdList(args []string, globalDir string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", globalDir, "board directory (env: BOARD_DIR, default: .board)")
	topic := fs.String("topic", "", "filter by topic")
	if err := fs.Parse(args); err != nil {
		return err
	}

	store := NewStore(resolveDir(*dir))
	msgs, err := store.LoadMessages()
	if err != nil {
		return err
	}
	summaries := SummarizeThreads(msgs, strings.TrimSpace(*topic))
	if len(summaries) == 0 {
		writeOut(stdout, "(no posts)\n")
		return nil
	}

	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	writeOut(tw, "ID\tTOPIC\tAUTHOR\tREPLIES\tLATEST\tTITLE\n")
	for _, s := range summaries {
		writeOutf(tw, "#%d\t%s\t%s\t%d\t%s\t%s\n",
			s.Root.ID, s.Root.Topic, s.Root.Author, s.ReplyCount, s.LatestAt, s.Root.Title)
	}
	return tw.Flush()
}

func cmdRead(args []string, globalDir string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", globalDir, "board directory (env: BOARD_DIR, default: .board)")
	topic := fs.String("topic", "", "filter by topic")
	id := fs.Int("id", 0, "show thread for root post ID")
	since := fs.Int("since", 0, "only return messages with ID > since")
	compact := fs.Bool("compact", false, "compact output format")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *since < 0 {
		return fmt.Errorf("%w: %d", errInvalidSince, *since)
	}
	idSet := flagWasSet(fs, "id")
	if idSet && *id <= 0 {
		return fmt.Errorf("%w: %d", errInvalidRootID, *id)
	}

	store := NewStore(resolveDir(*dir))
	msgs, err := store.LoadMessages()
	if err != nil {
		return err
	}
	topicFilter := strings.TrimSpace(*topic)
	byID := indexMessages(msgs)

	if idSet {
		target, ok := byID[*id]
		if !ok {
			return fmt.Errorf("%w: #%d", errMessageMissing, *id)
		}
		rootID := resolveRootID(target, byID)
		var thread []Message
		for _, msg := range msgs {
			if resolveRootID(msg, byID) != rootID {
				continue
			}
			if topicFilter != "" && msg.Topic != topicFilter {
				continue
			}
			if msg.ID <= *since {
				continue
			}
			thread = append(thread, msg)
		}
		if len(thread) == 0 {
			writeOut(stdout, "(no messages)\n")
			return nil
		}
		printThreaded(stdout, thread, byID, *compact)
		return nil
	}

	if flagWasSet(fs, "since") {
		var filtered []Message
		for _, msg := range msgs {
			if msg.ID <= *since {
				continue
			}
			if topicFilter != "" && msg.Topic != topicFilter {
				continue
			}
			filtered = append(filtered, msg)
		}
		if len(filtered) == 0 {
			writeOut(stdout, "(no messages)\n")
			return nil
		}
		printChronological(stdout, filtered, *compact)
		return nil
	}

	var filtered []Message
	for _, msg := range msgs {
		if topicFilter != "" && msg.Topic != topicFilter {
			continue
		}
		filtered = append(filtered, msg)
	}
	if len(filtered) == 0 {
		writeOut(stdout, "(no messages)\n")
		return nil
	}
	printThreaded(stdout, filtered, byID, *compact)
	return nil
}

func cmdStatus(args []string, globalDir string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", globalDir, "board directory (env: BOARD_DIR, default: .board)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	store := NewStore(resolveDir(*dir))
	msgs, err := store.LoadMessages()
	if err != nil {
		return err
	}
	status := ComputeStatus(msgs)

	writeOutf(stdout, "Posts: %d\n", status.TotalPosts)
	writeOutf(stdout, "Replies: %d\n", status.TotalReplies)
	writeOutf(stdout, "Latest ID: #%d\n", status.LatestID)

	writeOut(stdout, "Topics:\n")
	if len(status.ByTopic) == 0 {
		writeOut(stdout, "  (none)\n")
	} else {
		for _, topic := range sortedMapKeys(status.ByTopic) {
			writeOutf(stdout, "  %s: %d\n", topic, status.ByTopic[topic])
		}
	}

	writeOut(stdout, "Authors:\n")
	if len(status.ByAuthor) == 0 {
		writeOut(stdout, "  (none)\n")
	} else {
		for _, author := range sortedMapKeys(status.ByAuthor) {
			writeOutf(stdout, "  %s: %d\n", author, status.ByAuthor[author])
		}
	}
	return nil
}

func printChronological(w io.Writer, msgs []Message, compact bool) {
	for i, msg := range msgs {
		if i > 0 && !compact {
			writeOut(w, "\n")
		}
		if compact {
			snippet := oneLine(msg.Body)
			if msg.ParentID == 0 {
				writeOutf(w, "#%d [%s] %s (%s) %s: %s\n", msg.ID, msg.Topic, msg.Author, msg.CreatedAt, msg.Title, snippet)
			} else {
				writeOutf(w, "#%d -> #%d [%s] %s (%s): %s\n", msg.ID, msg.ParentID, msg.Topic, msg.Author, msg.CreatedAt, snippet)
			}
			continue
		}
		if msg.ParentID == 0 {
			writeOutf(w, "#%d [post] topic=%s author=%s time=%s title=%q\n", msg.ID, msg.Topic, msg.Author, msg.CreatedAt, msg.Title)
		} else {
			writeOutf(w, "#%d [reply -> #%d] topic=%s author=%s time=%s\n", msg.ID, msg.ParentID, msg.Topic, msg.Author, msg.CreatedAt)
		}
		writeOut(w, msg.Body)
		writeOut(w, "\n")
	}
}

func printThreaded(w io.Writer, msgs []Message, byID map[int]Message, compact bool) {
	groups := make(map[int][]Message)
	var rootOrder []int
	seenRoot := make(map[int]bool)

	for _, msg := range msgs {
		rootID := resolveRootID(msg, byID)
		if !seenRoot[rootID] {
			seenRoot[rootID] = true
			rootOrder = append(rootOrder, rootID)
		}
		groups[rootID] = append(groups[rootID], msg)
	}
	sort.Ints(rootOrder)

	for gi, rootID := range rootOrder {
		if gi > 0 && !compact {
			writeOut(w, "\n---\n\n")
		}
		group := groups[rootID]
		for mi, msg := range group {
			if mi > 0 && !compact {
				writeOut(w, "\n")
			}
			indent := ""
			if msg.ParentID != 0 {
				depth := replyDepth(msg, byID)
				if depth < 1 {
					depth = 1
				}
				if depth > 4 {
					depth = 4
				}
				indent = strings.Repeat("  ", depth)
			}
			if compact {
				snippet := oneLine(msg.Body)
				if msg.ParentID == 0 {
					writeOutf(w, "%s#%d [%s] %s (%s) %s: %s\n", indent, msg.ID, msg.Topic, msg.Author, msg.CreatedAt, msg.Title, snippet)
				} else {
					writeOutf(w, "%s#%d -> #%d [%s] %s (%s): %s\n", indent, msg.ID, msg.ParentID, msg.Topic, msg.Author, msg.CreatedAt, snippet)
				}
				continue
			}
			if msg.ParentID == 0 {
				writeOutf(w, "%s#%d [post] topic=%s author=%s time=%s title=%q\n", indent, msg.ID, msg.Topic, msg.Author, msg.CreatedAt, msg.Title)
			} else {
				writeOutf(w, "%s#%d [reply -> #%d] topic=%s author=%s time=%s\n", indent, msg.ID, msg.ParentID, msg.Topic, msg.Author, msg.CreatedAt)
			}
			for _, line := range strings.Split(strings.ReplaceAll(msg.Body, "\r\n", "\n"), "\n") {
				writeOutf(w, "%s%s\n", indent, line)
			}
		}
	}
}

func oneLine(s string) string {
	replaced := strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " ")
	return strings.TrimSpace(replaced)
}

func readBody(fs *flag.FlagSet, body, bodyFile string, useStdin bool, stdin io.Reader) (string, error) {
	bodySet := flagWasSet(fs, "body")
	fileSet := flagWasSet(fs, "body-file")
	sources := 0
	if bodySet {
		sources++
	}
	if fileSet {
		sources++
	}
	if useStdin {
		sources++
	}
	if sources > 1 {
		return "", errMultipleBodies
	}
	if sources == 0 {
		return "", errMissingBody
	}
	if bodySet {
		return body, nil
	}
	if fileSet {
		data, err := os.ReadFile(bodyFile)
		if err != nil {
			return "", fmt.Errorf("read body file %s: %w", bodyFile, err)
		}
		return string(data), nil
	}
	data, err := io.ReadAll(stdin)
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	return string(data), nil
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func writeOut(w io.Writer, s string) {
	if _, err := io.WriteString(w, s); err != nil {
		// Output stream write errors cannot be recovered meaningfully in CLI output helpers.
		return
	}
}

func writeOutf(w io.Writer, format string, args ...any) {
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		// Output stream write errors cannot be recovered meaningfully in CLI output helpers.
		return
	}
}

func writeErrLine(w io.Writer, err error) {
	writeOutf(w, "error: %s\n", err.Error())
}
