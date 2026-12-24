package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"
)

func (a *App) enroll(ctx context.Context, name string, args []string) int {
	fl := flags(name)
	replace := fl.Bool("replace", false, "")
	out := fl.String("out", "", "")
	common := fl.Bool("common", false, "")
	var only []string
	fl.Var(onlyFlag(&only), "only", "")
	pos, code, done := a.parse(fl, args, 1)
	if done {
		return code
	}
	if *common && len(only) > 0 {
		return a.wrongUsage("--only and --common exclude each other", help(name))
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	o, err := newOut(*out)
	if err != nil {
		return a.fail(model.ExitConfig, err)
	}
	defer o.discard()
	if !*common && len(only) == 0 {
		var again []string
		if *replace {
			again = append(again, "--replace")
		}
		if *out != "" {
			again = append(again, "--out", *out)
		}
		if only, code, done = a.listToEnroll(ctx, c, pos[0], *replace, again); done {
			return code
		}
	}
	var res api.EnrollResponse
	err = c.call(ctx, callLimit, "POST", "/v1/nodes/enroll", api.EnrollRequest{ID: pos[0], Replace: *replace}, &res)
	if err != nil {
		var no *refusal
		if !*replace && errors.As(err, &no) && no.status == http.StatusConflict && no.code == model.ExitConfig {
			err = fmt.Errorf("%w; to let another machine take its place, or the same one join again, add --replace", err)
		}
		return a.fail(exitCode(err), err)
	}
	access, err := tlsid.ParseAccess(res.Access)
	if err == nil {
		a.noticeLoopback(access.Host)
	}
	// The list goes in the string here: the coordinator is not asked, and may be of
	// a version that does not know of it.
	if len(only) > 0 {
		if err != nil {
			return a.fail(model.ExitConfig, fmt.Errorf("the coordinator gave a string that cannot say whose jobs the node takes: %w", err))
		}
		access.Only = strings.Join(only, ",")
		res.Access = access.String()
		a.notice("%s will take only the jobs of %s", pos[0], strings.Join(only, ", "))
	} else {
		a.notice("%s will take the jobs of everybody, unless its computer says otherwise: \"stormo agent only NAMES\" there", pos[0])
	}
	return a.deliver(o, res.Access, pos[0], "valid for 15 minutes and once: on the new node, give it to \"stormo agent --join -\"",
		"run the command again")
}

// node drains, resumes or removes one.
func (a *App) node(ctx context.Context, name string, args []string) int {
	pos, code, done := a.parse(flags(name), args, 1)
	if done {
		return code
	}
	c, ok := a.client()
	if !ok {
		return model.ExitConfig
	}
	verb := strings.TrimPrefix(name, "node ")
	method, path := "POST", "/v1/nodes/"+url.PathEscape(pos[0])+"/"+verb
	if verb == "remove" {
		method, path = "DELETE", "/v1/nodes/"+url.PathEscape(pos[0])
	}
	if verb == "resume" {
		return a.resume(ctx, c, pos[0], path)
	}
	if err := c.call(ctx, callLimit, method, path, nil, nil); err != nil {
		return a.fail(exitCode(err), err)
	}
	fmt.Fprintf(a.Stdout, "node %s: %s\n", pos[0], map[string]string{"drain": "draining", "remove": "removed"}[verb])
	return model.ExitOK
}

// resume says whose jobs the node takes, because its list may have grown while it
// was drained, and whether it was drained at all: after "stormo agent only" it can
// be too early.
func (a *App) resume(ctx context.Context, c *client, node, path string) int {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	res, err := c.do(ctx, "POST", path, nil)
	if err != nil {
		return a.fail(exitCode(err), err)
	}
	defer res.Body.Close()
	r := api.ResumeResponse{Drained: true} // a coordinator of 0.1.0 says no more
	if res.StatusCode != http.StatusNoContent {
		r = api.ResumeResponse{}
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&r); err != nil {
			err = &noAnswer{err}
			return a.fail(exitCode(err), err)
		}
	}
	scrub(&r)
	what, whose := "resumed", ""
	switch {
	case !r.Seen:
	case r.Drained && len(r.Only) == 0:
		whose = ", for the jobs of everybody"
	case r.Drained:
		whose = ", only for the jobs of " + strings.Join(r.Only, ", ")
	case len(r.Only) == 0:
		whose = "; it takes the jobs of everybody"
	default:
		whose = "; it takes only the jobs of " + strings.Join(r.Only, ", ")
	}
	if !r.Drained {
		what = "was not drained"
	}
	fmt.Fprintf(a.Stdout, "node %s: %s%s\n", node, what, whose)
	return model.ExitOK
}
