package ui

import (
	"fmt"
	"testing"

	"github.com/vitarb/swarm/internal/scaletest"
)

func BenchmarkProject(b *testing.B) {
	for _, n := range []int{20, 200, 2000, 5000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			v := scaletest.Scenario{Agents: n}.View(0)
			b.ReportAllocs()
			for b.Loop() {
				Project(v, scaletest.Now)
			}
		})
	}
}
