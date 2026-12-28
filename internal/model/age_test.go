package model

import (
	"testing"
	"time"
)

func TestAge(t *testing.T) {
	const day = 24 * time.Hour
	for d, want := range map[time.Duration]string{
		-time.Hour:              "less than a minute", // two clocks
		0:                       "less than a minute",
		59 * time.Second:        "less than a minute",
		time.Minute:             "1 min",
		time.Hour - time.Second: "59 min",
		time.Hour:               "1 h",
		2*day - time.Second:     "47 h",
		2 * day:                 "2 days",
		4*day + 23*time.Hour:    "4 days",
	} {
		if got := Age(d); got != want {
			t.Errorf("Age(%s) = %q, want %q", d, got, want)
		}
	}
}
