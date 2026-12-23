package platform

import (
	"context"
	"strings"
)

func power(ctx context.Context) (onAC bool, issues []string, err error) {
	var out [3]string
	for i, args := range [][]string{{"-g", "batt"}, {"-g", "custom"}, {"-g"}} {
		if out[i], _, err = output(ctx, "/usr/bin/pmset", args...); err != nil {
			return false, nil, err
		}
	}
	onAC = strings.Contains(out[0], "AC Power")
	issues = parsePmset(out[1], out[2])
	if !onAC {
		issues = append(issues, "running on battery")
	}
	return onAC, issues, nil
}
