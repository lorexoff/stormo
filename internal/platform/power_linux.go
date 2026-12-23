package platform

import "context"

func power(context.Context) (onAC bool, issues []string, err error) { return sysfsPower() }
