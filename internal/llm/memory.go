package llm

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/planner"
	"golang.org/x/text/unicode/norm"
)

const DefaultMaxStyleMemory = 8

// BuildStyleMemory extracts compact, recurring folder-preference signals from recent
// applied transactions so tame subtly adapts to the user's organizing style without extra config.
func BuildStyleMemory(txs []*history.Transaction, limit int) []string {
	if len(txs) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = DefaultMaxStyleMemory
	}

	type dirStat struct {
		dir       string
		count     int
		samples   []string
		sampleSet map[string]bool
		recency   int // lower index = more recent transaction
	}
	byDir := make(map[string]*dirStat)

	for txIdx, tx := range txs {
		if tx == nil || tx.Status != history.StatusApplied || len(tx.Moves) == 0 {
			continue
		}
		for _, mv := range tx.Moves {
			destDir := norm.NFC.String(planner.DestDir(mv.To))
			if destDir == "." || destDir == "" {
				continue
			}
			key := strings.ToLower(destDir)
			st, ok := byDir[key]
			if !ok {
				st = &dirStat{
					dir:       destDir,
					sampleSet: make(map[string]bool),
					recency:   txIdx,
				}
				byDir[key] = st
			}
			st.count++
			base := norm.NFC.String(path.Base(mv.From))
			if len(st.samples) < 2 && !st.sampleSet[base] && len([]rune(base)) <= 42 {
				st.sampleSet[base] = true
				st.samples = append(st.samples, base)
			}
		}
	}

	if len(byDir) == 0 {
		return nil
	}

	list := make([]*dirStat, 0, len(byDir))
	for _, st := range byDir {
		if len(st.samples) == 0 {
			continue
		}
		list = append(list, st)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].recency != list[j].recency {
			return list[i].recency < list[j].recency
		}
		if list[i].count != list[j].count {
			return list[i].count > list[j].count
		}
		return list[i].dir < list[j].dir
	})

	if len(list) > limit {
		list = list[:limit]
	}

	out := make([]string, 0, len(list))
	for _, st := range list {
		out = append(out, fmt.Sprintf("%s <= %s (%d files)", st.dir, strings.Join(st.samples, ", "), st.count))
	}
	return out
}
