package main

import (
	"runtime/debug"
	"testing"
)

func TestBuildVersion(t *testing.T) {
	module := func(v string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: v}}
	}
	checkout := module("v0.1.0+dirty")
	checkout.Settings = []debug.BuildSetting{{Key: "vcs", Value: "git"}}
	const pseudo = "v0.0.0-20261221100000-0123456789ab"
	for _, tc := range []struct {
		name, stamp string
		info        *debug.BuildInfo
		want        string
	}{
		{"release", "v0.1.0", checkout, "v0.1.0"},
		{"make", "1234-dirty", nil, "1234-dirty"},
		{"go install tag", "", module("v0.1.0"), "v0.1.0"},
		{"go install commit", "", module(pseudo), pseudo},
		{"local checkout", "", checkout, "dev"},
		{"local archive", "", module("(devel)"), "dev"},
		{"missing version", "", module(""), "dev"},
		{"missing build info", "", nil, "dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildVersion(tc.stamp, tc.info); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
