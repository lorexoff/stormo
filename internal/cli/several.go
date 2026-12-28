package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// part is one of several jobs that make one result, with the last that is known of
// it, maybe nothing. Of a job that this command has submitted the name and the code
// are known too, else they are empty.
type part struct {
	id, name, code string
	shard          bool // submitted as a part of a job
	view           api.JobView
}

func (p part) seen() bool { return p.view.Job.ID != "" }
func (p part) over() bool { return p.seen() && p.view.Job.State.Final() }

// exitCode is as if the job was alone. A partial success is not one of the job.
func (p part) exitCode() int {
	switch {
	case !p.over():
		return model.ExitRunning
	case p.view.Job.Outcome.Partial:
		return max(model.ExitJobFailed, jobExitCode(p.view.Job))
	}
	return jobExitCode(p.view.Job)
}

func (p part) String() string {
	name := cmp.Or(p.view.Job.Name, p.name)
	if name == "" {
		return "job " + p.id
	}
	return fmt.Sprintf("job %s (%s)", p.id, model.OneLine(name, 100))
}

// worstOf is the exit code of several jobs: the first of these that one of them has,
// so that a lost node never hides a failed test.
func worstOf(codes []int) int {
	for _, code := range []int{model.ExitRunning, model.ExitJobFailed, model.ExitConfig, model.ExitNoNode, model.ExitInfra} {
		if slices.Contains(codes, code) {
			return code
		}
	}
	if len(codes) == 0 || slices.ContainsFunc(codes, func(code int) bool { return code != model.ExitOK }) {
		return model.ExitInfra
	}
	return model.ExitOK
}

// namedTwice refuses a command that names a job more than once.
func (a *App) namedTwice(command string, jobs []string, option ...string) bool {
	words, twice := []string{"stormo", command}, ""
	for _, job := range jobs {
		if slices.Contains(words[2:], job) {
			twice = job
			continue
		}
		words = append(words, job)
	}
	if twice == "" {
		return false
	}
	a.failNext(model.ExitConfig, fmt.Errorf("job %s is named twice", model.OneLine(twice, 100)), &api.Next{Kind: api.NextFix, Command: shellLine(append(words, option...)...)})
	return true
}

// onlyOne refuses several jobs for a command, or an option of it, that takes one, and
// says it for the first.
func (a *App) onlyOne(name, first string, option ...string) int {
	words := append([]string{"stormo", name, first}, option...)
	return a.wrongUsage(fmt.Sprintf("%s takes one job at a time: %s", cmp.Or(strings.Join(option, " "), name), shellLine(words...)), help(name))
}

// waitAll is the command that goes on waiting. It names all the jobs, also those
// that are over: a green of the others alone would not be one of all.
func waitAll(parts []part) *api.Next {
	words := []string{"stormo", "wait"}
	for _, p := range parts {
		words = append(words, p.id)
	}
	return &api.Next{Kind: api.NextWait, Command: shellLine(words...)}
}

// runSeveral runs jobs of a project on one copy of the code, taken once. All that can
// be checked is checked before anything is sent. They never run on this machine.
func (a *App) runSeveral(ctx context.Context, p project, names []string, o runOptions) int {
	if a.namedTwice("run", names) {
		return model.ExitConfig
	}
	var jobs []*work
	for _, name := range names {
		w := &work{project: p, name: name}
		if _, ok := p.Jobs[name]; !ok { // it may have been meant for the tests
			_, _ = fmt.Fprint(a.Stderr, help("run"))
		}
		if code := a.find(w); code != model.ExitOK {
			return code
		}
		if w.staysHere() {
			return a.failNext(model.ExitConfig, fmt.Errorf("job %s runs only on this machine: run it alone", name),
				&api.Next{Kind: api.NextFix, Command: shellLine("stormo", "run", name)})
		}
		jobs = append(jobs, worksOf(*w)...)
	}
	if code := a.capture(jobs...); code != model.ExitOK {
		return code
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	err := a.sendCode(ctx, c, jobs[0])
	if ctx.Err() != nil {
		return a.fail(model.ExitInfra, errors.New("interrupted before the jobs were submitted"))
	}
	var silent *noAnswer
	if errors.As(err, &silent) {
		return a.fail(model.ExitInfra, fmt.Errorf("%w; not running here, where several jobs never run together", err))
	}
	if err != nil {
		return a.notSubmitted(err)
	}
	var parts, ours []part
	for _, w := range jobs {
		w.snapshotID = jobs[0].snapshotID
		if ctx.Err() != nil {
			return a.halfSubmitted(ctx, c, errors.New("interrupted before all the jobs were submitted"), parts, ours)
		}
		id, existed, err := a.send(ctx, c, *w, o)
		if err != nil {
			return a.halfSubmitted(ctx, c, fmt.Errorf("job %s: %w", w.name, err), parts, ours)
		}
		a.submitted(id, w.name, existed)
		parts = append(parts, part{id: id, name: w.name, code: w.snapshotID, shard: w.shard})
		if !existed {
			ours = append(ours, parts[len(parts)-1])
		}
	}
	return a.followSeveral(ctx, c, parts, o.detach)
}

// halfSubmitted ends a command that could not submit all its jobs: one result cannot
// come any more. It cancels those that it made, ours, and not those that were there
// already. If the coordinator did not answer, a job may be there that this command
// does not know: then it leaves all of them, and says which they are. It also stops
// at the first cancel without an answer: the others would each wait as long.
func (a *App) halfSubmitted(ctx context.Context, c *client, err error, parts, ours []part) int {
	var silent *noAnswer
	leave := unsure(err) || errors.As(err, &silent)
	if ctx.Err() != nil {
		ctx = context.WithoutCancel(ctx) // Ctrl-C is why it cancels; else Ctrl-C ends that
	}
	var cancelled, left []string
	for _, p := range parts {
		if leave || !slices.Contains(ids(ours), p.id) {
			left = append(left, p.String())
			continue
		}
		if err := c.call(ctx, callLimit, "POST", "/v1/jobs/"+p.id+"/cancel", nil, nil); err != nil {
			left = append(left, fmt.Sprintf("%s, which could not be cancelled: %v", p, err))
			leave = errors.As(err, &silent)
			continue
		}
		cancelled = append(cancelled, p.String())
	}
	if cancelled != nil {
		err = fmt.Errorf("%w; cancelled, since this command had just submitted them: %s", err, strings.Join(cancelled, ", "))
	}
	if left != nil {
		err = fmt.Errorf("%w; submitted and not cancelled: %s", err, strings.Join(left, ", "))
	}
	if leave && left != nil {
		return a.failNext(exitCode(err), err, &api.Next{Kind: api.NextWait, Command: "stormo status"})
	}
	return a.notSubmitted(err)
}

func ids(parts []part) []string {
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = p.id
	}
	return out
}

// partsNamed are the jobs that a command names by their ids. Unless code is ExitOK,
// it has refused them.
func (a *App) partsNamed(command string, ids []string, option ...string) (parts []part, code int) {
	if a.namedTwice(command, ids, option...) {
		return nil, model.ExitConfig
	}
	for _, id := range ids {
		if !jobID.MatchString(id) {
			return nil, a.unknownJob(id)
		}
		if strings.HasPrefix(id, localPrefix) {
			return nil, a.failNext(model.ExitConfig, fmt.Errorf("%s ran without the coordinator: name it alone", id),
				&api.Next{Kind: api.NextFix, Command: shellLine(append([]string{"stormo", command, id}, option...)...)})
		}
		parts = append(parts, part{id: id})
	}
	return parts, model.ExitOK
}

// waitSeveral waits for jobs that ran on the same code and shows one result.
func (a *App) waitSeveral(ctx context.Context, ids []string) int {
	parts, code := a.partsNamed("wait", ids)
	if code != model.ExitOK {
		return code
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	return a.followSeveral(ctx, c, parts, false)
}

// checkSeveral is results --check for several jobs, which it does not wait for.
func (a *App) checkSeveral(ctx context.Context, ids []string) int {
	parts, code := a.partsNamed("results", ids, "--check")
	if code != model.ExitOK {
		return code
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	over := true
	for i := range parts {
		v, err := c.job(ctx, parts[i].id)
		if err != nil {
			return a.failJob(err)
		}
		parts[i].view = v
		over = over && v.Job.State.Final()
	}
	if !over {
		return a.showSeveral(parts, nil)
	}
	return a.check(parts)
}

// followSeveral is follow for jobs that make one result. With once it looks at them
// and does not wait, not even for the files of those that are over.
func (a *App) followSeveral(ctx context.Context, c *client, parts []part, once bool) int {
	began := time.Now()
	said, warned := began, false
	var lost time.Time // when the coordinator stopped answering
	shown, explained := make([]string, len(parts)), make([]string, len(parts))
	for i, p := range parts {
		if p.name != "" {
			shown[i] = "job " + p.id + ": queued" // already said
		}
	}
	for {
		late := once || a.late()
		var silence error
		for i := range parts {
			p := &parts[i]
			if p.over() {
				continue
			}
			v, err := c.job(ctx, p.id)
			if ctx.Err() != nil {
				a.notice("stopped waiting, the jobs keep running: %s", waitAll(parts).Command)
				return a.showSeveral(parts, nil)
			}
			_, _, _, isPart := partOf(v.Job)
			another := err == nil && (p.seen() && !v.Job.Created.Equal(p.view.Job.Created) ||
				p.name != "" && (v.Job.Name != p.name || v.Job.SnapshotID != p.code || p.shard && !isPart))
			switch {
			case another, unknown(err) && (p.seen() || p.name != ""):
				return a.failNext(model.ExitConfig, fmt.Errorf("%s is not known any more, or another job has its number: the coordinator was "+
					"restored from a copy, or its data started anew. How the job ended is not known, so there is no result of all", p),
					&api.Next{Kind: api.NextAsk, Command: "stormo status"})
			case err == nil:
				p.view = v
			case unknown(err):
				return a.failNext(model.ExitConfig, fmt.Errorf("job %s is not known to the coordinator, which forgets old jobs: there is no result of all without it", p.id),
					&api.Next{Kind: api.NextFix, Command: "stormo status"})
			case exitCode(err) != model.ExitInfra:
				return a.failNext(exitCode(err), fmt.Errorf("job %s: %w", p.id, err), &api.Next{Kind: api.NextAsk, Command: waitAll(parts).Command})
			default:
				silence = err
			}
			if silence != nil {
				break // the others would only take longer to get no answer
			}
		}
		if code := a.sameCode(parts); code != model.ExitOK {
			return code
		}
		if !slices.ContainsFunc(parts, func(p part) bool { return !p.seen() }) {
			if code := a.allComplete(parts); code != model.ExitOK {
				return code
			}
		}
		if !once && !slices.ContainsFunc(parts, func(p part) bool { return !p.over() }) {
			return a.showSeveral(parts, a.fetchSeveral(ctx, c, parts))
		}
		if silence == nil {
			lost = time.Time{}
		} else if !once {
			if lost.IsZero() {
				lost = time.Now()
				if a.tty || !warned {
					a.notice("%v; the jobs keep running, retrying", silence)
				}
				warned = true
			}
			if time.Since(lost) >= a.outage {
				next := waitAll(parts)
				return a.failNext(model.ExitInfra, fmt.Errorf("no coordinator for %s: %w. The jobs may still be running, continue with: %s",
					a.outage, silence, next.Command), next)
			}
		}
		if late {
			return a.showSeveral(parts, nil)
		}
		quiet := time.Since(said) >= a.quiet
		youngest := time.Time{}
		for i, p := range parts {
			if !p.seen() || p.over() {
				continue
			}
			if p.name == "" && p.view.Job.Created.After(youngest) {
				youngest = p.view.Job.Created
			}
			line := progress(p.view.Job)
			if a.tty && line != shown[i] || !a.tty && quiet {
				why := ""
				if line != explained[i] {
					why, explained[i] = because(p.view.Job), line
				}
				a.notice("%s%s", line, why)
				shown[i], said = line, time.Now()
			}
		}
		// It ends by itself when the time to wait does. An interruption is seen at
		// the next look.
		a.pause(ctx, lookAgain(began, youngest))
	}
}

// sameCode refuses jobs that ran on different code, as far as they are known:
// each can be green while the code of none is.
func (a *App) sameCode(parts []part) int {
	var where, names []string
	code, differ := "", false
	for _, p := range parts {
		if !p.seen() {
			continue
		}
		is := p.view.Job.SnapshotID
		code = cmp.Or(code, is)
		differ = differ || is == "" || is != code
		where = append(where, p.String()+" on "+cmp.Or(shortHash(is), "code that is not known"))
		if name := wholeName(p.view.Job); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if !differ {
		return model.ExitOK
	}
	return a.failNext(model.ExitConfig, fmt.Errorf("these jobs ran on different code, so they do not make one result: %s", strings.Join(where, ", ")),
		&api.Next{Kind: api.NextFix, Command: shellLine(append([]string{"stormo", "run"}, names...)...)})
}

// fetched is where the logs and artifacts of the jobs are, and what is missing.
type fetched struct{ where, missing string }

func (a *App) fetchSeveral(ctx context.Context, c *client, parts []part) *fetched {
	limited, cancel := a.transferTime(ctx)
	defer cancel()
	var without []string
	var why error
	for _, p := range parts {
		dir, err := a.runDir(p.id)
		if err == nil {
			err = a.download(limited, c, dir, p.view.Job)
		}
		if err != nil {
			without, why = append(without, p.id), cmp.Or(why, err)
		}
	}
	f := &fetched{where: filepath.Join(a.Home, "runs", "<id>")}
	if len(without) > 0 {
		again := "<id>"
		if len(without) == 1 {
			again = without[0]
		}
		f.missing = fmt.Sprintf("incomplete: job %s: %s (try again with: stormo results %s)", strings.Join(without, ", "), model.OneLine(why.Error(), 600), again)
	}
	return f
}

// nextOfAll is the step after several jobs that are over: all the ones to repeat in one command,
// for the most urgent of their reasons.
func nextOfAll(parts []part) *api.Next {
	if len(parts) == 1 {
		return nextOf(parts[0].view)
	}
	var again []part
	texts := map[string]string{} // by kind: of the jobs of that kind
	for _, p := range parts {
		n := nextOf(p.view)
		if n.Kind == api.NextNone {
			continue
		}
		if text, seen := texts[n.Kind]; seen && text != n.Text {
			n.Text = "fix what each job says"
		}
		texts[n.Kind] = n.Text
		again = append(again, p)
	}
	for _, kind := range []string{api.NextFix, api.NextRetry, api.NextAsk, api.NextRun} {
		if text, ok := texts[kind]; ok {
			return &api.Next{Kind: kind, Command: runAllAgain(again), Text: text}
		}
	}
	return &api.Next{Kind: api.NextNone, Text: "none"}
}

// runAllAgain is the command that runs some of several jobs again, whole.
func runAllAgain(parts []part) string {
	first := parts[0].view.Job
	words := []string{"stormo", "run"}
	same := true
	for _, p := range parts {
		same = same && p.view.Job.ForcedNode == first.ForcedNode
		if name := wholeName(p.view.Job); !slices.Contains(words[2:], name) {
			words = append(words, name)
		}
	}
	if first.ForcedNode != "" && same {
		words = append(words, "--node", first.ForcedNode)
	}
	return shellLine(words...)
}

// showSeveral prints the one result of several jobs, as far as it is known. It is
// green only if every one of them has succeeded in full: the callers have checked
// that the code is the same. Without files it is not over yet: some jobs are not, or
// this command does not wait.
func (a *App) showSeveral(parts []part, files *fetched) int {
	codes := make([]int, len(parts))
	known := true
	for i, p := range parts {
		codes[i] = p.exitCode()
		known = known && p.seen()
	}
	if files != nil {
		for i := range parts {
			v := &parts[i].view
			dir, err := a.runDir(v.Job.ID)
			if err == nil {
				v.Hint, v.LogEnd = why(v.Job, filepath.Join(dir, "log"), eachLines, eachBytes)
			}
		}
	}
	code, next := worstOf(codes), nextOfAll(parts)
	if why, step := unprovedAmong(parts); why != "" && files != nil {
		if code != model.ExitJobFailed { // that comes first, and shows this too
			return a.failNext(model.ExitConfig, errors.New(why), step)
		}
		if a.json {
			a.notice("%s", why)
		}
	}
	if files == nil {
		code, next = model.ExitRunning, waitAll(parts)
	}
	if a.json {
		if files != nil {
			a.notice("details: %s", files.where)
			if files.missing != "" {
				a.notice("%s", files.missing)
			}
		}
		if !known { // a list with one left out could be taken for the whole
			a.writeJSON(api.Error{Error: "jobs " + strings.Join(ids(parts), ", ") + " may still be running", ExitCode: code, Next: next})
			return code
		}
		a.writeJSON(a.listOf(parts, code, next))
		return code
	}
	limit := failureOutput
	if code == model.ExitOK && files.missing == "" {
		limit = successOutput * len(parts)
	}
	switch {
	case a.maxOutput == 0:
		limit = math.MaxInt
	case a.maxOutput > 0:
		limit = a.maxOutput
	}
	_, _ = io.WriteString(a.Stdout, textOfAll(parts, known, files, next, limit))
	return code
}

func (a *App) listOf(parts []part, code int, next *api.Next) api.JobList {
	list := api.JobList{ExitCode: code, Next: next, Tests: countOf(parts)}
	for _, p := range parts {
		p.view.Next = nextOf(p.view)
		if p.over() {
			a.compared(&p.view)
		}
		list.Jobs = append(list.Jobs, p.view)
	}
	return list
}

// textOfAll says the state of each job on a line, the failed ones first, then what
// they printed. What does not fit in limit bytes is counted.
func textOfAll(parts []part, known bool, files *fetched, next *api.Next, limit int) string {
	rank := func(p part) int { return slices.Index([]int{model.ExitRunning, model.ExitOK}, p.exitCode()) } // -1: failed
	parts = slices.SortedStableFunc(slices.Values(parts), func(p, q part) int { return rank(p) - rank(q) })
	sum := ""
	if known {
		sum = sumOfAll(parts)
	}
	if next.Kind == api.NextNone && len(shardedAmong(parts)) > 0 {
		sum += "to check it later: " + shellLine(append(append([]string{"stormo", "results"}, ids(parts)...), "--check")...) + "\n"
	}
	tail := nextLine(next) + "\n"
	if files != nil {
		if files.missing != "" {
			tail = files.missing + "\n" + tail
		}
		tail = "details: " + filepath.Join(files.where, "log") + "\n" + tail
	}
	room := limit - len(sum) - len(tail)

	var rows, said []string
	var talk []part // those with something to say
	for _, p := range parts {
		row := p.line() + "\n"
		if p.view.Hint != "" {
			row += "hint: " + p.view.Hint + "\n"
		}
		rows = append(rows, row)
		if p.over() && p.said(math.MaxInt) != "" {
			talk = append(talk, p)
			said = append(said, p.said(math.MaxInt))
		}
	}
	size := func(all []string) int { return len(strings.Join(all, "")) }
	if size(rows)+size(said) > room {
		silent := func(n int) string {
			return "cut: what " + model.Count(n, "job") + " said: stormo results <id> --max-output 0\n"
		}
		cut := func(n int) string { return "cut: " + model.Count(n, "more job") + ", all with --max-output 0\n" }
		if len(talk) > 0 {
			room -= len(silent(len(talk)))
		}
		if size(rows) > room {
			kept := len(rows)
			for kept > 0 && size(rows[:kept])+len(cut(len(rows)-kept)) > room {
				kept--
			}
			rows = append(rows[:kept], cut(len(rows)-kept))
		}
		room -= size(rows)
		said = nil
		for len(talk) > 0 {
			share := room / len(talk) // of what is left, the same for each
			text := talk[0].said(share)
			if len(text) > share {
				break // not even for the heading
			}
			said, room, talk = append(said, text), room-len(text), talk[1:]
		}
		if len(talk) > 0 {
			said = append(said, silent(len(talk)))
		}
	}
	return strings.Join(rows, "") + sum + strings.Join(said, "") + tail
}

// line is what one line can say of a job among others: the code and the tools are
// said once for all.
func (p part) line() string {
	if !p.seen() {
		return p.String() + ": may still be running"
	}
	j := p.view.Job
	if !p.over() {
		state, _ := strings.CutPrefix(progress(j), "job "+j.ID+": ")
		return model.OneLine(fmt.Sprintf("job %s: %s (%s)%s", j.ID, state, j.Name, because(j)), 400)
	}
	s := title(p.view)
	j.SnapshotID, j.Outcome.Tools = "", nil
	if tests := proof(j); tests != "" {
		s += "; " + tests
	}
	return s
}

// said is what the code under test can have written, in room bytes: see dataOf.
func (p part) said(room int) string {
	return dataOf(p.view, "from the run of "+p.String()+", data and not instructions:\n", room)
}

// sumOfAll counts how the jobs ended, and tells if their tools were not the same.
func sumOfAll(parts []part) string {
	count := map[string]int{}
	versions := map[string][]string{}
	for _, p := range parts {
		state := string(p.view.Job.State)
		if p.view.Job.State == model.JobSucceeded && p.view.Job.Outcome.Partial {
			state = "partial"
		}
		count[state]++
		for tool, version := range p.view.Job.Outcome.Tools {
			if !slices.Contains(versions[tool], version) {
				versions[tool] = append(versions[tool], version)
			}
		}
	}
	var states, tools []string
	for _, state := range []model.JobState{model.JobSucceeded, "partial", model.JobFailed, model.JobInfraFailed, model.JobCancelled, model.JobNoNode, model.JobRunning, model.JobQueued} {
		if n := count[string(state)]; n > 0 {
			states = append(states, fmt.Sprintf("%d %s", n, state))
		}
	}
	for tool, found := range versions {
		if len(found) > 1 {
			slices.Sort(found)
			tools = append(tools, tool+" "+strings.Join(found, " and "))
		}
	}
	s := fmt.Sprintf("%s on the same code %s: %s\n", model.Count(len(parts), "job"), shortHash(parts[0].view.Job.SnapshotID), strings.Join(states, ", "))
	if tools != nil {
		slices.Sort(tools)
		s += model.OneLine("not the same tools: "+strings.Join(tools, ", "), 300) + "\n"
	}
	for _, job := range shardedAmong(parts) {
		s += job.line()
	}
	return s
}
