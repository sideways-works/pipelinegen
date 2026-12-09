package affected

import (
	"slices"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/recording"
)

// NameUntold says, for each selected slice p bound to everything for want of a list whose last
// recording a correlator couldn't tell, which correlators those were: the slice has a list, set aside
// until a run records it again, and "no recording yet" sent readers looking for a new test.
func NameUntold(p *Plan) {
	if p.Lists == nil || len(p.Lists.CannotTell) == 0 {
		return
	}

	for i := range p.Suites {
		sp := &p.Suites[i]

		for _, sl := range sp.Selected {
			ms := p.Lists.CannotTell[sp.Suite+"/"+sl.Name]
			if len(ms) == 0 {
				continue
			}

			for j, r := range sp.Reasons[sl.Label] {
				if r.What == noListYet {
					sp.Reasons[sl.Label][j].What = untoldList(ms)
				}
			}
		}
	}
}

func untoldList(ms []recording.Mark) string {
	var names []string

	for _, m := range ms {
		if !slices.Contains(names, m.Plugin) {
			names = append(names, m.Plugin)
		}
	}

	slices.Sort(names)

	return strings.Join(names, ", ") + " couldn't tell what it touched when it last ran (the plan's lists say why), " +
		"so it is bound to every unit the plugins list until a run records it again"
}
