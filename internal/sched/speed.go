package sched

import (
	"maps"
	"math"
	"slices"
	"time"
)

// Run is how long one clean run of a job took on a computer.
type Run struct {
	Node, Job string // Job is project + "/" + name
	Took      time.Duration
}

// Speed is how long a computer takes beside the fastest one, for the same jobs.
type Speed struct {
	Times float64 // 1 for the fastest, one decimal; 0 while not known
	Than  string  // the fastest; "" for itself, or while not known
	Runs  int     // of jobs that the fastest ran too; for itself, that any other did
}

// TrustedRuns is how many runs a computer needs before its speed is told.
const TrustedRuns = 5

// Speeds compares each computer with the fastest, on the jobs both ran. It only
// tells: the choice of a computer does not use it. Medians, so that one slow
// run changes nothing, of logarithms, so that half and twice weigh the same.
func Speeds(runs []Run) map[string]Speed {
	jobs := map[string]map[string][]float64{} // job, computer, log times
	for _, r := range runs {
		if jobs[r.Job] == nil {
			jobs[r.Job] = map[string][]float64{}
		}
		jobs[r.Job][r.Node] = append(jobs[r.Job][r.Node], math.Log(float64(r.Took)))
	}
	worth := map[string][]float64{} // computer: each run less the usual time of its job
	for _, nodes := range jobs {
		if len(nodes) < 2 {
			continue
		}
		// One vote for each computer, or who ran a job most decides its time.
		var votes []float64
		for _, logs := range nodes {
			votes = append(votes, median(logs))
		}
		usual := median(votes)
		for node, logs := range nodes {
			for _, l := range logs {
				worth[node] = append(worth[node], l-usual)
			}
		}
	}
	// The fastest is chosen among the computers with enough runs.
	fastest, best := "", 0.0
	for _, node := range slices.Sorted(maps.Keys(worth)) {
		if len(worth[node]) < TrustedRuns {
			continue
		}
		if m := median(worth[node]); fastest == "" || m < best {
			fastest, best = node, m
		}
	}
	// The others are compared with it only on the jobs that both ran: a number
	// that goes through a third computer can be far from the truth.
	beside := map[string][]float64{} // computer: each run less that of the fastest
	for _, nodes := range jobs {
		if len(nodes[fastest]) == 0 {
			continue
		}
		its := median(nodes[fastest])
		for node, logs := range nodes {
			if node == fastest {
				continue
			}
			for _, l := range logs {
				beside[node] = append(beside[node], l-its)
			}
		}
	}
	speeds := map[string]Speed{}
	compared := false
	for node, v := range beside {
		s := Speed{Runs: len(v)}
		if len(v) >= TrustedRuns {
			s.Times, s.Than = math.Round(math.Exp(median(v))*10)/10, fastest
			compared = true
		}
		speeds[node] = s
	}
	if fastest != "" {
		s := Speed{Runs: len(worth[fastest])}
		if compared {
			s.Times = 1
		}
		speeds[fastest] = s
	}
	// Without one to choose, each still says how far it is from having enough.
	if fastest == "" {
		for node, v := range worth {
			speeds[node] = Speed{Runs: len(v)}
		}
	}
	return speeds
}

// median sorts v, which is not empty. Of two in the middle, their mean.
func median(v []float64) float64 {
	slices.Sort(v)
	return (v[(len(v)-1)/2] + v[len(v)/2]) / 2
}
