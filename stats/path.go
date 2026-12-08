package stats

import (
	"os"
	"path/filepath"
	"strings"
)

// expandPath expands "~" and makes the result absolute. An empty value is an
// error, because a silently empty directory would write into the process's
// working directory.
func expandPath(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", os.ErrInvalid
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		trimmed = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(trimmed, "~"), "/"))
	}
	return filepath.Abs(trimmed)
}
