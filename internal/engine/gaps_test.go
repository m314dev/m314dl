package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/m314dev/m314dl/internal/tstest"
)

func TestTimeGaps(t *testing.T) {
	var g tstest.Gen // 25 fps
	frames := func(n int) (b []byte) {
		for i := 0; i < n; i++ {
			b = append(b, g.NextFrame()...)
		}
		return b
	}
	data := append(g.Tables(), frames(100)...)
	whole := filepath.Join(t.TempDir(), "whole.ts")
	os.WriteFile(whole, data, 0o644)
	if n, _, err := TimeGaps(whole, 3*time.Second); err != nil || n != 0 {
		t.Fatalf("clean stream: %d gaps, err %v", n, err)
	}

	frames(100)                              // four seconds the source left out
	data = append(data, make([]byte, 72)...) // junk at the join
	data = append(data, frames(100)...)
	cut := filepath.Join(t.TempDir(), "cut.ts")
	os.WriteFile(cut, data, 0o644)
	n, total, err := TimeGaps(cut, 3*time.Second)
	if err != nil || n != 1 || total < 4*time.Second || total > 5*time.Second {
		t.Fatalf("cut stream: %d gaps, %v skipped, err %v", n, total, err)
	}
}
