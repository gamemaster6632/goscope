package budget_test

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"

	"github.com/local/goscope/internal/budget"
)

func TestLayoutShowsWhatFitsInOrder(t *testing.T) {
	l := budget.NewLayout(1000, 50)
	a := l.Block("rows")
	a.Head(2, "first")
	a.Item(1, "  1")
	a.Item(0, "  2")
	b := a.Block("notes")
	b.Item(3, "nested")
	l.Block("").Head(0, "last")
	const want = "first\n  1\n  2\nnested\nlast\n"
	for range 2 {
		if got := l.String(); got != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}
	}
}

func TestLayoutCutsTheHighestRanksFirst(t *testing.T) {
	l := budget.NewLayout(240)
	l.Block("").Head(0, "header")
	rows := l.Block("rows")
	rows.Head(1, "ledger:")
	for i := range 40 {
		rows.Item(2, fmt.Sprintf("  row %02d", i))
	}
	states := l.Block("states")
	states.Head(0, "matrix:")
	for i := range 4 {
		states.Item(0, fmt.Sprintf("  state %d", i))
	}
	rows.Item(1, "  a flagged row")
	const want = `header
ledger:
  row 00
  row 01
  row 02
  row 03
  row 04
  row 05
  row 06
  row 07
  a flagged row
  ... +32 rows omitted
matrix:
  state 0
  state 1
  state 2
  state 3
... [truncated: +32 lines omitted; raise -budget]
`
	if got := l.String(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLayoutHidesABlockWithoutItsParent(t *testing.T) {
	l := budget.NewLayout(200)
	parent := l.Block("rows")
	parent.Head(2, strings.Repeat("p", 100))
	parent.Block("notes").Item(0, "about the parent")
	l.Block("").Head(1, strings.Repeat("t", 90))
	want := strings.Repeat("t", 90) + "\n... [truncated: +2 lines omitted; raise -budget]\n"
	if got := l.String(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLayoutSharesSpace(t *testing.T) {
	count := func(out, prefix string) int { return strings.Count(out, "\n"+prefix) }
	fill := func(b *budget.Block, rank int, name string) {
		b.Head(0, "== "+name)
		for i := range 50 {
			b.Item(rank, fmt.Sprintf("%s %02d", name, i))
		}
	}

	l := budget.NewLayout(600)
	fill(l.Block("rows"), 1, "long")
	fill(l.Block("rows"), 1, "late")
	out := l.String()
	if a, b := count(out, "long"), count(out, "late"); a < 10 || a-b > 1 || b > a {
		t.Errorf("blocks of one rank must take turns, got %d and %d lines:\n%s", a, b, out)
	}

	l = budget.NewLayout(600, 100, 40)
	fill(l.Block("rows"), 1, "first")
	fill(l.Block("rows"), 2, "second")
	out = l.String()
	if a, b := count(out, "first"), count(out, "second"); a < 10 || b < 10 || a >= b {
		t.Errorf("a capped rank must leave space to the next one, got %d and %d lines:\n%s", a, b, out)
	}

	l = budget.NewLayout(300, 100, 40)
	fill(l.Block("rows"), 1, "only")
	uncapped := budget.NewLayout(300)
	fill(uncapped.Block("rows"), 1, "only")
	if got, want := l.String(), uncapped.String(); got != want || !strings.Contains(got, "omitted") {
		t.Errorf("space that no later rank needs must not stay unused:\n%s\nwant:\n%s", got, want)
	}
}

// TestLayoutNeverDropsSilently checks generated layouts at every budget: the limit holds, what is
// shown keeps its order, and everything missing is counted, in place and in total.
func TestLayoutNeverDropsSilently(t *testing.T) {
	type entry struct {
		text string
		item bool
	}
	for seed := range int64(40) {
		rng := rand.New(rand.NewSource(seed))
		build := func(maxBytes int) (*budget.Layout, [][]entry) {
			rng.Seed(seed)
			l := budget.NewLayout(maxBytes, 90, 60)
			var last *budget.Block
			blocks := make([][]entry, 1+rng.Intn(6))
			for i := range blocks {
				noun := fmt.Sprintf("n%d", i)
				b := l.Block(noun)
				if last != nil && rng.Intn(3) == 0 {
					b = last.Block(noun)
				}
				last = b
				for j := range 1 + rng.Intn(12) {
					e := entry{text: fmt.Sprintf("b%d.%d %s", i, j, strings.Repeat("x", rng.Intn(30))), item: j > 0 && rng.Intn(5) > 0}
					if e.item {
						b.Item(rng.Intn(4), e.text)
					} else {
						b.Head(rng.Intn(4), e.text)
					}
					blocks[i] = append(blocks[i], e)
				}
			}
			return l, blocks
		}
		for maxBytes := 20; maxBytes < 1600; maxBytes += 7 {
			l, blocks := build(maxBytes)
			out := l.String()
			if len(out) > maxBytes {
				t.Fatalf("seed %d: %d bytes exceed the budget of %d", seed, len(out), maxBytes)
			}
			if maxBytes < 128 {
				continue // the footer may be abbreviated
			}
			var want strings.Builder
			missing := 0
			for i, entries := range blocks {
				shown, hidden := 0, 0
				for _, e := range entries {
					if strings.Contains(out, e.text+"\n") {
						want.WriteString(e.text + "\n")
						shown++
						continue
					}
					missing++
					if e.item {
						hidden++
					}
				}
				if shown > 0 && hidden > 0 {
					want.WriteString(fmt.Sprintf("  ... +%d n%d omitted\n", hidden, i))
				}
			}
			if missing > 0 {
				want.WriteString("... [truncated: +" + strconv.Itoa(missing) + " lines omitted; raise -budget]\n")
			}
			if out != want.String() {
				t.Fatalf("seed %d, budget %d: got:\n%s\nwant:\n%s", seed, maxBytes, out, want.String())
			}
		}
	}
}
