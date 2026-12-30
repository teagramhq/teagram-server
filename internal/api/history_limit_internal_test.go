package api

import "testing"

func TestClampHistoryLimit(t *testing.T) {
	t.Parallel()
	for requested, want := range map[int]int32{-1: 20, 0: 20, 1: 1, 100: 100, 101: 100} {
		if got := clampHistoryLimit(requested); got != want {
			t.Errorf("clampHistoryLimit(%d) = %d, want %d", requested, got, want)
		}
	}
}
