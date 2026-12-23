package file

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	anchoreddiff "github.com/rogpeppe/go-internal/diff"
	"github.com/uvwt/agentdock/internal/textutil"
)

const maxDiffOutputBytes = 64 << 20

type diffStats struct {
	FilesChanged int
	Insertions   int
	Deletions    int
}

func unifiedDiffPreview(path, oldContent, newContent string, maxBytes int) (string, bool, diffStats, error) {
	output := anchoreddiff.Diff("a/"+path, []byte(oldContent), "b/"+path, []byte(newContent))
	if len(output) > 0 {
		// 该实现会额外输出 diff 命令头；工具契约只返回 unified diff。
		if newline := bytes.IndexByte(output, '\n'); newline >= 0 {
			output = output[newline+1:]
		}
	}
	if len(output) > maxDiffOutputBytes {
		return "", false, diffStats{}, fmt.Errorf("diff output exceeds %d bytes (observed %d bytes)", maxDiffOutputBytes, len(output))
	}
	stats := countDiffStats(string(output))
	truncated := textutil.SafeTruncateBytes(output, maxBytes)
	return truncated.Text, truncated.Truncated, stats, nil
}

// countDiffStats counts changed lines in a unified diff. Hunk line counts from
// the @@ headers decide which lines are content, so a deleted line "-- x" or an
// added line "++ x" is not mistaken for a ---/+++ file header. Files are counted
// once per file section that has at least one inserted or deleted line.
func countDiffStats(diffText string) diffStats {
	stats := diffStats{}
	oldLeft, newLeft := 0, 0
	fileChanged := false
	flush := func() {
		if fileChanged {
			stats.FilesChanged++
		}
		fileChanged = false
	}
	for _, line := range strings.Split(diffText, "\n") {
		if oldLeft > 0 || newLeft > 0 {
			switch {
			case line == "" || line[0] == ' ':
				oldLeft--
				newLeft--
				continue
			case line[0] == '-':
				oldLeft--
				stats.Deletions++
				fileChanged = true
				continue
			case line[0] == '+':
				newLeft--
				stats.Insertions++
				fileChanged = true
				continue
			case line[0] == '\\':
				continue
			}
			// Not a hunk line: the hunk was shorter than its header claimed.
			oldLeft, newLeft = 0, 0
		}
		if strings.HasPrefix(line, "@@ ") {
			if o, n, ok := parseHunkCounts(line); ok {
				oldLeft, newLeft = o, n
			}
			continue
		}
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "--- ") {
			flush()
		}
	}
	flush()
	return stats
}

// parseHunkCounts reads the old and new line counts from "@@ -a[,b] +c[,d] @@".
func parseHunkCounts(header string) (int, int, bool) {
	fields := strings.Fields(header)
	if len(fields) < 3 || !strings.HasPrefix(fields[1], "-") || !strings.HasPrefix(fields[2], "+") {
		return 0, 0, false
	}
	count := func(span string) (int, bool) {
		_, length, found := strings.Cut(span[1:], ",")
		if !found {
			return 1, true
		}
		n, err := strconv.Atoi(length)
		return n, err == nil && n >= 0
	}
	o, okOld := count(fields[1])
	n, okNew := count(fields[2])
	return o, n, okOld && okNew
}
