package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestRoutesRegisterTogether(t *testing.T) {
	// ServeMux panics on a malformed or conflicting pattern.
	mux := http.NewServeMux()
	seen := map[Route]bool{}
	for _, r := range Routes {
		if seen[r] {
			t.Errorf("%s listed twice", r.Pattern())
		}
		seen[r] = true
		mux.HandleFunc(r.Pattern(), func(http.ResponseWriter, *http.Request) {})
	}
	if len(Routes) != 43 {
		t.Errorf("%d routes, want 43", len(Routes))
	}
}

func TestExpand(t *testing.T) {
	for _, tc := range []struct {
		r    Route
		args []string
		want string
	}{
		{RouteNodes, nil, "/v1/nodes"},
		{RouteNodePoll, []string{"n1"}, "/v1/nodes/n1/poll"},
		{RouteTaskCancel, []string{"r-1", "t.2"}, "/v1/runs/r-1/tasks/t.2/cancel"},
		{RouteLogGet, []string{"a/b", "x y"}, "/v1/attempts/a%2Fb/logs/x%20y"},
	} {
		if got := tc.r.Expand(tc.args...); got != tc.want {
			t.Errorf("%s.Expand(%q) = %q, want %q", tc.r.Path, tc.args, got, tc.want)
		}
	}
	for _, args := range [][]string{nil, {"r", "t", "extra"}} {
		func() {
			defer func() {
				if p := recover(); p == nil || !strings.Contains(p.(string), "values") {
					t.Errorf("Expand(%q) did not panic: %v", args, p)
				}
			}()
			RouteTaskCancel.Expand(args...)
		}()
	}
}
