// Package diff produces line-based unified diffs with no external dependencies.
//
// Agent edits are usually localized, so the common prefix and suffix are trimmed
// first and an LCS table is built only for the changed middle. If the middle is
// too large, it falls back to "replace the whole middle", which is still a
// correct (if coarse) diff.
package diff

import (
	"fmt"
	"strings"
)

// Kind of a line operation.
type Kind int

const (
	Equal Kind = iota
	Delete
	Insert
)

// Op is one line in the edit script.
type Op struct {
	Kind Kind
	Text string
	A    int // 0-based line index in old (Equal/Delete), else position
	B    int // 0-based line index in new (Equal/Insert), else position
}

// AddedLine is a line present in the new file but not the old one.
type AddedLine struct {
	Line int // 1-based line number in the new file
	Text string
}

// Result of diffing two texts.
type Result struct {
	Ops   []Op
	Added []AddedLine
}

const maxLCSCells = 4_000_000

// SplitLines splits text into lines without trailing newlines.
func SplitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// Lines diffs two texts line by line.
func Lines(oldText, newText string) Result {
	a, b := SplitLines(oldText), SplitLines(newText)
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	var ops []Op
	for i := 0; i < pre; i++ {
		ops = append(ops, Op{Equal, a[i], i, i})
	}
	ops = append(ops, middle(a[pre:len(a)-suf], b[pre:len(b)-suf], pre, pre)...)
	for i := 0; i < suf; i++ {
		ai, bi := len(a)-suf+i, len(b)-suf+i
		ops = append(ops, Op{Equal, a[ai], ai, bi})
	}
	var added []AddedLine
	for _, op := range ops {
		if op.Kind == Insert {
			added = append(added, AddedLine{Line: op.B + 1, Text: op.Text})
		}
	}
	return Result{Ops: ops, Added: added}
}

func middle(a, b []string, aOff, bOff int) []Op {
	n, m := len(a), len(b)
	var ops []Op
	if n == 0 || m == 0 || (n+1)*(m+1) > maxLCSCells {
		for i, l := range a {
			ops = append(ops, Op{Delete, l, aOff + i, bOff})
		}
		for j, l := range b {
			ops = append(ops, Op{Insert, l, aOff + n, bOff + j})
		}
		return ops
	}
	// lcs[i][j] = LCS length of a[i:], b[j:]
	w := m + 1
	lcs := make([]int32, (n+1)*w)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i*w+j] = lcs[(i+1)*w+j+1] + 1
			} else if lcs[(i+1)*w+j] >= lcs[i*w+j+1] {
				lcs[i*w+j] = lcs[(i+1)*w+j]
			} else {
				lcs[i*w+j] = lcs[i*w+j+1]
			}
		}
	}
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, Op{Equal, a[i], aOff + i, bOff + j})
			i++
			j++
		case lcs[(i+1)*w+j] >= lcs[i*w+j+1]:
			ops = append(ops, Op{Delete, a[i], aOff + i, bOff + j})
			i++
		default:
			ops = append(ops, Op{Insert, b[j], aOff + i, bOff + j})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, Op{Delete, a[i], aOff + i, bOff + j})
	}
	for ; j < m; j++ {
		ops = append(ops, Op{Insert, b[j], aOff + i, bOff + j})
	}
	return ops
}

// Unified renders the diff in unified format with ctx lines of context.
// Returns "" if there are no changes.
func (r Result) Unified(name string, ctx int) string {
	var changed []int
	for i, op := range r.Ops {
		if op.Kind != Equal {
			changed = append(changed, i)
		}
	}
	if len(changed) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n", name, name)
	start := 0
	for start < len(changed) {
		end := start
		for end+1 < len(changed) && changed[end+1]-changed[end] <= 2*ctx+1 {
			end++
		}
		lo := max(0, changed[start]-ctx)
		hi := min(len(r.Ops), changed[end]+ctx+1)
		var aCount, bCount int
		for _, op := range r.Ops[lo:hi] {
			if op.Kind != Insert {
				aCount++
			}
			if op.Kind != Delete {
				bCount++
			}
		}
		aStart, bStart := r.Ops[lo].A+1, r.Ops[lo].B+1
		if aCount == 0 {
			aStart--
		}
		if bCount == 0 {
			bStart--
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", aStart, aCount, bStart, bCount)
		for _, op := range r.Ops[lo:hi] {
			prefix := " "
			if op.Kind == Delete {
				prefix = "-"
			} else if op.Kind == Insert {
				prefix = "+"
			}
			sb.WriteString(prefix + op.Text + "\n")
		}
		start = end + 1
	}
	return sb.String()
}
