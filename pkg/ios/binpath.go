package ios

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var defaultUnixBinarySearchDirs = []string{
	"/opt/homebrew/bin",
	"/usr/local/bin",
	"/usr/bin",
	"/bin",
	"/usr/sbin",
	"/sbin",
}

// ResolveBinary locates an external executable (e.g. xcrun, idb, xcodebuild), falling back
// to standard macOS/Unix system and Homebrew directories when PATH is minimal.
func ResolveBinary(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("ios: binary name must not be empty")
	}
	if found, err := exec.LookPath(trimmed); err == nil && strings.TrimSpace(found) != "" {
		return found, nil
	} else if runtime.GOOS == "windows" || strings.ContainsAny(trimmed, `/\`) {
		return "", err
	}
	for _, dir := range defaultUnixBinarySearchDirs {
		candidate := filepath.Join(dir, trimmed)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", &exec.Error{Name: trimmed, Err: exec.ErrNotFound}
}
