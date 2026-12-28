package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Limits of what an outcome says about the tests. A node sends an outcome in
// 1 MiB of JSON, where a byte can take six.
const (
	MaxFailures = 100
	MaxProblems = 20
	MaxMessage  = 300 // bytes of the message of a failure

	maxName     = 500      // bytes of a package, test, file or problem
	maxFailures = 64 << 10 // bytes of all the failures together
	maxTools    = 32
	maxTool     = 100 // bytes of a name or version
	maxStage    = 40
	// Bytes of a reason or a summary. An agent cuts them at half of this, and may
	// add the names of what it could not deliver.
	maxOutcomeText = 64 << 10
)

// Tests is what the reports of a suite say.
type Tests struct {
	Executed int `json:"executed"`
	Failed   int `json:"failed"` // all of them, also those not in Failures
	Skipped  int `json:"skipped"`
	// Set is a hash of the tests that ran, equal for the same ones: see TestKey.
	Set string `json:"set,omitempty"`
	// All is that of all the tests in the reports, also the skipped ones.
	All      string `json:"all,omitempty"`
	Warnings int    `json:"warnings,omitempty"` // tests with one, whatever their result, and files that Node counts as one
	// Incomplete means that there can be more failures than Failed: a report is
	// missing or in doubt, or a command failed without saying why.
	Incomplete bool `json:"incomplete,omitempty"`
	// Failures are the first MaxFailures at most.
	Failures []Failure `json:"failures,omitempty"`
	// Problems are reasons not to trust the reports, MaxProblems at most: any of
	// them fails the job.
	Problems []string `json:"problems,omitempty"`
}

// Failure is one failed test. Its text comes from the code under test. Package,
// File and Test identify the test; the message and the line can change.
type Failure struct {
	// Package is the folder of the package with pnpm-packages, the class name of
	// the test case with junit.
	Package string `json:"package,omitempty"`
	Test    string `json:"test"`
	File    string `json:"file,omitempty"` // from the root of the project
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`

	// Key tells the test from any other, also where its names were cut: see
	// TestKey.
	Key string `json:"key,omitempty"`
	// Cut lists which of package, test and file the test cannot be asked for by:
	// they were cut or cleaned, or no such file was found.
	Cut string `json:"cut,omitempty"`
	// Shared means that another test that ran has the same Key.
	Shared bool `json:"shared,omitempty"`
	// Suite marks a failure of a suite itself, such as of its teardown.
	Suite bool `json:"suite,omitempty"`
	// Status is StatusNew or StatusKnown, once compared with an earlier run.
	Status string `json:"status,omitempty"`
}

// What Failure.Status can be.
const (
	StatusNew   = "new"
	StatusKnown = "known"
)

// TestKey is the identity of a test, from its whole names after the secrets and
// the folder of the node are taken out.
func TestKey(names ...string) string {
	b, _ := json.Marshal(names) // it never fails
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

var testKey = regexp.MustCompile(`^[0-9a-f]{32}$`)

// bound cleans and limits a failure.
func (f Failure) bound() Failure {
	var cut []string
	clean := func(what string, s *string) {
		whole := *s
		*s = OneLine(whole, maxName)
		if *s != whole || strings.Contains(f.Cut, what) {
			cut = append(cut, what)
		}
	}
	clean("package", &f.Package)
	clean("test", &f.Test)
	clean("file", &f.File)
	f.Cut = strings.Join(cut, ",")
	f.Line, f.Message = max(0, f.Line), OneLine(f.Message, MaxMessage)
	if !testKey.MatchString(f.Key) {
		f.Key = ""
	}
	if f.Status != StatusNew && f.Status != StatusKnown {
		f.Status = ""
	}
	return f
}

// String is the place to open, the test and the message.
func (f Failure) String() string {
	place := f.Package
	if f.File != "" {
		place = f.File
		if f.Line > 0 {
			place += ":" + strconv.Itoa(f.Line)
		}
	}
	parts := []string{place, f.Test, f.Message}
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "  ")
}

// Bound cleans and limits what the outcome says about tests and tools, and cuts its
// text. Doing it again changes nothing.
func (o *Outcome) Bound() {
	o.Stage = OneLine(o.Stage, maxStage)
	for _, text := range []*string{&o.Reason, &o.Summary} {
		if len(*text) > maxOutcomeText {
			*text = strings.ToValidUTF8((*text)[:maxOutcomeText], "")
		}
	}
	if o.Tests != nil {
		t := *o.Tests // that of the caller stays as it is
		t.Executed, t.Failed, t.Skipped, t.Warnings = max(0, t.Executed), max(0, t.Failed), max(0, t.Skipped), max(0, t.Warnings)
		t.Failures, t.Problems = nil, nil
		if !testKey.MatchString(t.Set) {
			t.Set = ""
		}
		if !testKey.MatchString(t.All) {
			t.All = ""
		}
		size := 0
		for _, f := range o.Tests.Failures[:min(len(o.Tests.Failures), MaxFailures)] {
			f = f.bound()
			if size += len(f.Package) + len(f.Test) + len(f.File) + len(f.Message); size > maxFailures {
				break
			}
			t.Failures = append(t.Failures, f)
		}
		for _, p := range o.Tests.Problems[:min(len(o.Tests.Problems), MaxProblems)] {
			t.Problems = append(t.Problems, OneLine(p, maxName))
		}
		o.Tests = &t
	}
	if len(o.Tools) > 0 {
		tools := map[string]string{}
		for _, name := range slices.Sorted(maps.Keys(o.Tools)) {
			if len(tools) < maxTools {
				tools[OneLine(name, maxTool)] = OneLine(o.Tools[name], maxTool)
			}
		}
		o.Tools = tools
	}
}

// Count writes a number of things, whose plural ends in s.
func Count(n int, thing string) string {
	if n != 1 {
		thing += "s"
	}
	return strconv.Itoa(n) + " " + thing
}

// OneLine makes one line of at most limit bytes of a text that is not to be
// trusted: nothing in it can end the line, move the cursor or turn the writing
// direction.
func OneLine(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\u2028' || r == '\u2029':
			return ' '
		case r == '\u200c' || r == '\u200d': // joiners, part of words in some scripts and of emoji
			return r
		// What nobody sees but a program reads: Cf has the direction marks and the
		// tags, which spell whole sentences, and these selectors do the same.
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r >= 0xE0100 && r <= 0xE01EF:
			return -1
		}
		return r
	}, s)
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit-3], "") + "..."
	}
	return s
}
