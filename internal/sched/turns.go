package sched

import (
	"cmp"
	"slices"

	"github.com/lorexoff/stormo/internal/model"
)

// Turns remembers in which order people, and the folders of each, are to be served:
// the lowest number first. Who is served, or is new, gets the next number and so
// enters behind. It is not stored, because to forget is harmless: all are new then,
// and enter in the order of their jobs.
type Turns struct {
	Last    int // the last number given
	people  map[string]int
	folders map[folder]int
}

type folder struct{ person, source string }

// maxTurns is how many people, or folders, are remembered before all are forgotten.
const maxTurns = 10_000

// Served moves the turns for a job that was assigned to a node. On a computer that
// takes the jobs of nobody else this costs a person nothing.
func (t *Turns) Served(job model.Job, on model.Node) {
	person, only := model.Person(job.Submitter), on.Info.Limits.Only
	if len(only) == 0 || slices.ContainsFunc(only, func(name string) bool { return model.Person(name) != person }) {
		enter(t, &t.people, person)
	}
	enter(t, &t.folders, folder{person, job.Source})
}

func enter[K comparable](t *Turns, turns *map[K]int, who K) int {
	if *turns == nil || len(*turns) >= maxTurns {
		*turns = map[K]int{}
	}
	t.Last++
	(*turns)[who] = t.Last
	return t.Last
}

// Order sorts left, which are indexes of jobs, as they have to be looked at: by the
// turn of the person, then what is narrow, then by the turn of the folder, then the
// oldest. Who is new enters in the order of left: at the start of a pass, that of the
// jobs, the oldest first. It holds until Last changes.
func (t *Turns) Order(jobs []model.Job, narrow []bool, left []int) {
	type place struct{ person, wide, folder, index int }
	places := make([]place, len(left))
	for i, index := range left {
		person := model.Person(jobs[index].Submitter)
		from := folder{person, jobs[index].Source}
		p := place{person: t.people[person], folder: t.folders[from], index: index}
		if p.person == 0 {
			p.person = enter(t, &t.people, person)
		}
		if p.folder == 0 {
			p.folder = enter(t, &t.folders, from)
		}
		if !narrow[index] {
			p.wide = 1
		}
		places[i] = p
	}
	slices.SortFunc(places, func(a, b place) int {
		return cmp.Or(a.person-b.person, a.wide-b.wide, a.folder-b.folder, a.index-b.index)
	})
	for i, p := range places {
		left[i] = p.index
	}
}

// Narrow reports whether at most one common node could ever run the job. Behind the
// others of its person it would find that node taken by work that can go elsewhere.
// Only what it needs counts, not that it was sent to a node by name: that would be a
// way to go first.
func Narrow(job model.Job, nodes []model.Node) bool {
	common := 0
	for _, n := range nodes {
		if len(n.Info.Limits.Only) == 0 && (neverSeen(n) || incompatible(job, n.Info) == "") {
			common++
		}
	}
	return common <= 1
}
