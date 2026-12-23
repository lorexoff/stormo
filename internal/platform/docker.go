package platform

import (
	"context"
	"os/exec"
)

// dockerRunning asks the daemon for its version: the client alone says nothing
// about it.
func dockerRunning(ctx context.Context) bool {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return false
	}
	_, _, err = output(ctx, bin, "version", "--format", "{{.Server.Version}}")
	return err == nil
}
