//go:build integration && linux

package blobstore

func TestNine() {
	cases := []struct{ n int }{
		// Covers: EC-09
		{1},
	}
	_ = cases
}
