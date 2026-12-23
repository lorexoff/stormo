//go:build docker

package services

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
)

func TestUpDownRealCompose(t *testing.T) {
	dir := t.TempDir()
	compose := `services:
  redis:
    image: redis:7-alpine
    ports: ["127.0.0.1::6379"]
    healthcheck:
      test: ["CMD", "redis-cli", "ping"]
      interval: 1s
      retries: 20
  once:
    image: redis:7-alpine
    command: ["true"]
    depends_on: [redis]
`
	if err := os.WriteFile(filepath.Join(dir, config.ServicesFile), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &config.Services{Compose: config.ServicesFile, Names: []string{"redis", "once"}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	r, err := Up(ctx, dir, "itest", dir, s, []string{"redis", "once"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env, err := r.Expand(map[string]string{"ADDR": "127.0.0.1:{{redis.port}}"})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", env["ADDR"], 5*time.Second)
	if err != nil {
		r.Down(ctx)
		t.Fatal(err)
	}
	conn.Close()
	if err := r.Down(ctx); err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command("docker", "compose", "ls", "-a", "--filter", "name="+r.project).CombinedOutput()
	if strings.Contains(string(out), r.project) {
		t.Fatalf("project left behind: %s", out)
	}
}
