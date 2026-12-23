package budget

import (
	"math"
	"strconv"
)

// Layout fits blocks of ranked lines into a byte budget. When everything fits, it shows the blocks
// in order and in full. Otherwise it grants space rank by rank, lowest first, and within a rank
// gives every block one line in turn, so a long block cannot crowd out the others. A block that is
// cut ends with a count of its missing items.
type Layout struct {
	maxBytes int
	caps     []int
	blocks   []*Block
}

// Block is a heading and the items below it.
type Block struct {
	layout *Layout
	parent *Block // without a line of the parent, this block would seem to belong to another one
	noun   string // names the items in the omission count
	items  int
	lines  []line
	grant  grant
}

type line struct {
	rank  int
	text  string
	item  bool
	shown bool
}

// grant is what a block has been given so far.
type grant struct {
	lines  int
	hidden int  // items not shown yet
	held   int  // bytes kept for the omission count
	cut    bool // a line did not fit; showing later ones would hide the gap
}

// NewLayout returns an empty layout. While later ranks need space too, rank r may use at most
// caps[r] percent of what the earlier ranks left; ranks beyond the list are not capped.
func NewLayout(maxBytes int, caps ...int) *Layout {
	return &Layout{maxBytes: maxBytes, caps: caps, blocks: nil}
}

// Block starts a new block below all previous ones.
func (l *Layout) Block(noun string) *Block {
	return l.add(nil, noun)
}

// Block starts a new block, below all previous ones, that is shown only if this one is.
func (b *Block) Block(noun string) *Block {
	return b.layout.add(b, noun)
}

func (l *Layout) add(parent *Block, noun string) *Block {
	b := &Block{
		layout: l, parent: parent, noun: noun, items: 0, lines: nil,
		grant: grant{lines: 0, hidden: 0, held: 0, cut: false},
	}
	l.blocks = append(l.blocks, b)
	return b
}

// Head appends a line that is not an item. Lower ranks matter more.
func (b *Block) Head(rank int, text string) {
	b.lines = append(b.lines, line{rank: rank, text: text, item: false, shown: false})
}

// Item appends an item. Lower ranks matter more.
func (b *Block) Item(rank int, text string) {
	b.lines = append(b.lines, line{rank: rank, text: text, item: true, shown: false})
	b.items++
}

func (b *Block) omission(n int) string {
	return "  ... +" + strconv.Itoa(n) + " " + b.noun + " omitted"
}

// show shows the line if it fits and returns the space it takes. As long as items are missing, that
// includes room for their count.
func (b *Block) show(ln *line, space int) (int, bool) {
	hidden, held := b.grant.hidden, 0
	if ln.item {
		hidden--
	}
	if hidden > 0 {
		held = len(b.omission(b.items)) + 1
	}
	cost := len(ln.text) + 1 + held - b.grant.held
	if b.grant.cut || cost > space || b.parent != nil && b.parent.grant.lines == 0 {
		b.grant.cut = true
		return 0, false
	}
	ln.shown = true
	b.grant = grant{lines: b.grant.lines + 1, hidden: hidden, held: held, cut: false}
	return cost, true
}

// serve shows lines of one rank while the space lasts and returns how much they take.
func (l *Layout) serve(rank, space int) int {
	used := 0
	next := make([]int, len(l.blocks))
	for progress := true; progress; {
		progress = false
		for i, b := range l.blocks {
			for next[i] < len(b.lines) && b.lines[next[i]].rank != rank {
				next[i]++
			}
			if next[i] == len(b.lines) {
				continue
			}
			if cost, ok := b.show(&b.lines[next[i]], space-used); ok {
				used += cost
				progress = true
			}
			next[i]++
		}
	}
	return used
}

// String renders the layout within its budget.
func (l *Layout) String() string {
	w := New(l.maxBytes)
	space := w.maxBytes - w.reserve()
	var need []int // by rank
	total := 0
	for _, b := range l.blocks {
		b.grant = grant{lines: 0, hidden: b.items, held: 0, cut: false}
		for i, ln := range b.lines {
			b.lines[i].shown = false
			for len(need) <= ln.rank {
				need = append(need, 0)
			}
			need[ln.rank] += len(ln.text) + 1
			total += len(ln.text) + 1
		}
	}
	fits := total <= space
	for rank, n := range need {
		total -= n
		allowed := space
		if fits {
			allowed = math.MaxInt // no omission count will need the room held for it
		} else if rank < len(l.caps) {
			allowed = max(space*l.caps[rank]/100, space-total)
		}
		space -= l.serve(rank, allowed)
	}

	omitted := 0
	for _, b := range l.blocks {
		for _, ln := range b.lines {
			if ln.shown {
				w.Line(ln.text)
			} else {
				omitted++
			}
		}
		if b.grant.lines > 0 && b.grant.hidden > 0 {
			w.Line(b.omission(b.grant.hidden))
		}
	}
	w.Skip(omitted)
	return w.String()
}
