package fleet

import (
	"strings"
	"testing"
)

func TestFormatOutputFoldsCarriageReturnsAndDockerProgress(t *testing.T) {
	raw := "Pulling image...\r\n" +
		"Downloading 10%\rDownloading 50%\rDownloading 100%\r\n" +
		" 56962a3d23fa Pulling fs layer 0B\n" +
		" 51bc978bdf34 Pulling fs layer 0B\n" +
		" 56962a3d23fa Downloading 4MB\n" +
		" 56962a3d23fa Extracting 1B\n" +
		" 56962a3d23fa Extracting 1B\n" +
		" 56962a3d23fa Extracting 2B\n" +
		" 56962a3d23fa Pull complete 0B\n" +
		" 51bc978bdf34 Pull complete 0B\n" +
		"Container started\n"

	got := FormatOutput(raw, OutputOptions{FoldProgress: true})
	if strings.Contains(got, "Downloading 10%") || strings.Contains(got, "Extracting 1B") {
		t.Fatalf("expected progress spam to be folded, got:\n%s", got)
	}
	for _, want := range []string{"Pulling image...", "Downloading 100%", "56962a3d23fa Pull complete 0B", "51bc978bdf34 Pull complete 0B", "Container started"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing expected line %q in:\n%s", want, got)
		}
	}
}

func TestFormatOutputDedupTailAndMaxBytes(t *testing.T) {
	raw := "a\nspam\nspam\nspam\nspam\nb\nc\nd\n"
	folded := FormatOutput(raw, OutputOptions{FoldProgress: true})
	if !strings.Contains(folded, "spam (repeated 4 times)") {
		t.Fatalf("expected repeated line summary, got:\n%s", folded)
	}

	tailed := FormatOutput("l1\nl2\nl3\nl4\nl5\n", OutputOptions{TailLines: 2})
	if !strings.Contains(tailed, "3 earlier lines omitted") || !strings.HasSuffix(tailed, "l4\nl5\n") {
		t.Fatalf("unexpected tail output:\n%s", tailed)
	}

	big := strings.Repeat("0123456789\n", 100)
	capped := FormatOutput(big, OutputOptions{MaxBytes: 50})
	if !strings.Contains(capped, "output truncated") || len(capped) > 140 {
		t.Fatalf("unexpected truncated output (len=%d):\n%s", len(capped), capped)
	}
}
