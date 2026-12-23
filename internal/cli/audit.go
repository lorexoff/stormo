package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

func (a *App) audit(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	fl.BoolVar(&a.json, "json", a.json, "")
	since := 24 * time.Hour
	durationFlag(fl, "since", &since)
	until := ""
	fl.Func("until", "", func(s string) error {
		if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
			until = s
			return nil
		}
		ago, err := parseDuration(s)
		until = strconv.FormatInt(int64(ago/time.Second), 10)
		if err != nil {
			return errors.New("not a time such as 2026-01-31T12:00:00Z, nor how long ago, such as 2d")
		}
		return nil
	})
	if _, code, done := a.parse(fl, args, 0); done {
		return code
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	var log api.AuditLog
	if err := c.call(ctx, manifestLimit, "GET", fmt.Sprintf("/v1/audit?seconds=%d&until=%s", int64(since/time.Second), url.QueryEscape(until)), nil, &log); err != nil {
		return a.fail(exitCode(err), err)
	}
	for i := range log.Events {
		for _, s := range []*string{&log.Events[i].Who, &log.Events[i].Action, &log.Events[i].Object, &log.Events[i].Outcome, &log.Events[i].Detail} {
			*s = plain(*s)
		}
	}
	if log.More && len(log.Events) > 0 {
		before := []string{"stormo", "audit", "--since", inDays(since), "--until", log.Events[0].Time.UTC().Format(time.RFC3339Nano)}
		if a.json {
			before = append(before, "--json")
		}
		defer a.notice("these are the last %d rows of that time; the older ones: %s", len(log.Events), shellLine(before...))
	}
	if a.json {
		a.writeJSON(log)
		return model.ExitOK
	}
	for _, e := range log.Events {
		line := fmt.Sprintf("%s  %-18s %-16s %-18s %s", e.Time.Local().Format("2006-01-02 15:04:05"), e.Who, e.Action, e.Object, e.Outcome)
		if e.Detail != "" {
			line += "  " + e.Detail
		}
		if e.Count > 1 {
			line += fmt.Sprintf("  %d times", e.Count)
		}
		_, _ = fmt.Fprintln(a.Stdout, strings.TrimSpace(line))
	}
	return model.ExitOK
}

// inDays writes a duration as durationFlag takes it.
func inDays(d time.Duration) string {
	const day = 24 * time.Hour
	if d%day == 0 {
		return fmt.Sprintf("%dd", d/day)
	}
	return d.String()
}
