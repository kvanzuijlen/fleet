package fleet

import (
	"fmt"
	"regexp"
	"strings"
)

// OutputOptions controls optional progress-bar folding, tailing, and byte capping of command output.
type OutputOptions struct {
	FoldProgress bool // collapse \r overwrites and repeated Docker/CLI progress lines
	TailLines    int  // if > 0, keep only the last TailLines lines
	MaxBytes     int  // if > 0, keep at most MaxBytes from the end of the output
}

var dockerProgressLineRe = regexp.MustCompile(`^\s*([0-9a-f]{12})\s+(Downloading|Extracting|Waiting|Verifying Checksum|Pulling fs layer|Download complete|Pull complete|Already exists)\b`)

// FormatOutput sanitizes and optionally trims command output according to opts.
func FormatOutput(raw string, opts OutputOptions) string {
	if raw == "" {
		return ""
	}
	out := strings.ReplaceAll(raw, "\r\n", "\n")

	if opts.FoldProgress {
		out = foldProgressLines(out)
	}
	if opts.TailLines > 0 {
		out = tailOutputLines(out, opts.TailLines)
	}
	if opts.MaxBytes > 0 && len(out) > opts.MaxBytes {
		out = truncateOutputTail(out, opts.MaxBytes)
	}
	return out
}

func foldProgressLines(s string) string {
	hadTrailingNL := strings.HasSuffix(s, "\n")
	rawLines := strings.Split(s, "\n")
	if hadTrailingNL && len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	// Step 1: Collapse carriage-return overwrites within each line.
	crFolded := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		if strings.ContainsRune(line, '\r') {
			parts := strings.Split(line, "\r")
			chosen := ""
			for i := len(parts) - 1; i >= 0; i-- {
				if strings.TrimSpace(parts[i]) != "" {
					chosen = parts[i]
					break
				}
			}
			line = chosen
		}
		crFolded = append(crFolded, line)
	}

	// Step 2: Collapse Docker layer progress spam (keep only the latest status per 12-hex layer ID within contiguous progress blocks).
	layerCollapsed := make([]string, 0, len(crFolded))
	layerIdx := make(map[string]int)
	for _, line := range crFolded {
		if m := dockerProgressLineRe.FindStringSubmatch(line); len(m) >= 2 {
			id := m[1]
			if pos, ok := layerIdx[id]; ok {
				layerCollapsed[pos] = line
			} else {
				layerIdx[id] = len(layerCollapsed)
				layerCollapsed = append(layerCollapsed, line)
			}
			continue
		}
		clear(layerIdx)
		layerCollapsed = append(layerCollapsed, line)
	}

	// Step 3: Collapse runs of >= 3 identical non-empty consecutive lines.
	deduped := make([]string, 0, len(layerCollapsed))
	for i := 0; i < len(layerCollapsed); {
		line := layerCollapsed[i]
		j := i + 1
		if strings.TrimSpace(line) != "" {
			for j < len(layerCollapsed) && layerCollapsed[j] == line {
				j++
			}
		}
		count := j - i
		if count >= 3 {
			deduped = append(deduped, fmt.Sprintf("%s (repeated %d times)", line, count))
		} else {
			for k := i; k < j; k++ {
				deduped = append(deduped, layerCollapsed[k])
			}
		}
		i = j
	}

	res := strings.Join(deduped, "\n")
	if hadTrailingNL && res != "" {
		res += "\n"
	}
	return res
}

func tailOutputLines(s string, n int) string {
	hadTrailingNL := strings.HasSuffix(s, "\n")
	lines := strings.Split(s, "\n")
	if hadTrailingNL && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) <= n {
		return s
	}
	omitted := len(lines) - n
	kept := lines[omitted:]
	header := fmt.Sprintf("[... %d earlier lines omitted ...]\n", omitted)
	res := header + strings.Join(kept, "\n")
	if hadTrailingNL {
		res += "\n"
	}
	return res
}

func truncateOutputTail(s string, maxBytes int) string {
	total := len(s)
	if total <= maxBytes {
		return s
	}
	tail := s[total-maxBytes:]
	if idx := strings.IndexByte(tail, '\n'); idx >= 0 && idx < len(tail)-1 {
		tail = tail[idx+1:]
	}
	return fmt.Sprintf("[... output truncated; showing last %d of %d bytes ...]\n%s", len(tail), total, tail)
}
