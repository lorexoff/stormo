package cli

import (
	"context"
	"errors"
	"fmt"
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
	pos, code, done := a.parse(fl, args, 1)
	if done {
		return code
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
	var res api.EnrollResponse
	err = c.call(ctx, callLimit, "POST", "/v1/nodes/enroll", api.EnrollRequest{ID: pos[0], Replace: *replace}, &res)
	if err != nil {
		var no *refusal
		if !*replace && errors.As(err, &no) && no.status == http.StatusConflict && no.code == model.ExitConfig {
			err = fmt.Errorf("%w; to let another machine take its place, or the same one join again, add --replace", err)
		}
		return a.fail(exitCode(err), err)
	}
	if access, err := tlsid.ParseAccess(res.Access); err == nil {
		a.noticeLoopback(access.Host)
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
	if err := c.call(ctx, callLimit, method, path, nil, nil); err != nil {
		return a.fail(exitCode(err), err)
	}
	fmt.Fprintf(a.Stdout, "node %s: %s\n", pos[0], map[string]string{"drain": "draining", "resume": "resumed", "remove": "removed"}[verb])
	return model.ExitOK
}
