package desktop

import "testing"

func TestIdleBalloonTarget(t *testing.T) {
	cases := []struct {
		memMiB uint
		want   int64 // MiB the guest must surrender
	}{
		{0, 0},   // unresolved spec: never balloon
		{256, 0}, // below the keep floor: keep everything
		{512, 0}, // exactly the keep floor
		{1024, 512},
		{2048, 1536}, // the VPS ship-box size: keep 512MiB
		{4096, 3072}, // keep a quarter
		{8192, 6144},
	}
	for _, tc := range cases {
		if got := idleBalloonTarget(tc.memMiB); got != tc.want<<20 {
			t.Errorf("idleBalloonTarget(%d) = %d bytes, want %d MiB", tc.memMiB, got, tc.want)
		}
	}
}
