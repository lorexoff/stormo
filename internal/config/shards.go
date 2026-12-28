package config

import (
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
)

// What a part of a job gets in its env: which one it is, from 1, and of how many.
const (
	ShardVar  = "STORMO_SHARD"
	ShardsVar = "STORMO_SHARDS"
)

const (
	minShards, maxShards = 2, 20 // status lists 20 jobs
	// With ".20of20" after it, the name of a part is still a valid one.
	maxShardedName = 56
)

var shardUse, shardsUse = regexp.MustCompile(`\$\{?` + ShardVar + `\b`), regexp.MustCompile(`\$\{?` + ShardsVar + `\b`)

// The number of a part written by hand: every part would run that share, and the
// others none.
var fixedShard = regexp.MustCompile(`--(?:shard|group)[= ]["']?\d`)

func partName(base string, n, of int) string { return fmt.Sprintf("%s.%dof%d", base, n, of) }

// Parts are the jobs that a job with shards stands for, in order, with their
// names. Without shards, or with a number that Validate refuses, there are none.
func Parts(name string, j Job) (names []string, jobs []Job) {
	if j.Shards == nil || *j.Shards < minShards || *j.Shards > maxShards {
		return nil, nil
	}
	of := *j.Shards
	for n := 1; n <= of; n++ {
		part := j
		part.Shards = nil
		if part.Env = maps.Clone(j.Env); part.Env == nil {
			part.Env = map[string]string{}
		}
		part.Env[ShardVar], part.Env[ShardsVar] = strconv.Itoa(n), strconv.Itoa(of)
		names, jobs = append(names, partName(name, n, of)), append(jobs, part)
	}
	return names, jobs
}

// PartOf tells which part of which job is the job with this name and env: only
// if both say the same.
func PartOf(name string, env map[string]string) (base string, n, of int, ok bool) {
	n, errN := strconv.Atoi(env[ShardVar])
	of, errOf := strconv.Atoi(env[ShardsVar])
	base, ok = strings.CutSuffix(name, partName("", n, of))
	if errN != nil || errOf != nil || !ok || base == "" || of < minShards || of > maxShards || n < 1 || n > of {
		return "", 0, 0, false
	}
	return base, n, of, true
}

// validateShards refuses what would let the parts be less than the job.
func validateShards(name string, j Job, fail func(string, ...any)) {
	if *j.Shards < minShards || *j.Shards > maxShards {
		fail("shards: write how many parts, from %d to %d, or leave it out", minShards, maxShards)
	}
	if len(name) > maxShardedName {
		fail("shards: the name of the job has more than %d characters, and those of its parts are longer: shorten it", maxShardedName)
	}
	if len(j.Needs.OS) != 1 {
		fail("shards: the parts must cut the same list of tests: write one system in needs.os, such as [linux]")
	}
	if j.Needs.Location == LocationLocal {
		fail("shards: parts go to the nodes: remove shards or location: local")
	}
	for _, v := range []string{ShardVar, ShardsVar} {
		if _, ok := j.Env[v]; ok {
			fail("shards: %s is set by Stormo: remove it from env", v)
		}
	}
	s := j.Suite
	switch {
	case s == nil:
		fail("shards need a suite: an exit code does not prove that a part ran a test")
		return
	case s.Type == SuitePnpm:
		fail("shards: Stormo writes the command of pnpm-packages, and one part of each package fails in small ones: use a junit suite")
		return
	}
	if !shardUse.MatchString(s.Run) || !shardsUse.MatchString(s.Run) {
		fail("shards: every part would run the same tests: write for example npx vitest run --shard=$%s/$%s", ShardVar, ShardsVar)
	}
	if fixedShard.MatchString(s.Run) {
		fail("shards: suite.run gives every part the same number: write $%s in its place", ShardVar)
	}
	if strings.Contains(s.Rerun, ShardVar) { // ShardsVar holds it too
		fail("shards: suite.rerun runs all the failures in one job, which is no part: take %s and %s out of it", ShardVar, ShardsVar)
	}
	if len(s.RequireExecuted) > 0 {
		fail("shards: with require_executed each part would need the test: put these tests in a job of their own")
	}
}
