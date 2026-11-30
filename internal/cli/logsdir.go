package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// saveLogs writes the whole log of every container that was read to dir/<namespace>/<pod>/<container>.log.
// Namespace, pod and container names come from the cluster, so they are checked and symlinks are refused:
// the files must never land outside dir.
func saveLogs(dir string, workloads []workloadHealth) error {
	for _, w := range workloads {
		for _, l := range w.Logs {
			if l.Error != "" {
				continue
			}
			if err := saveLog(dir, w.Namespace, l); err != nil {
				return err
			}
		}
	}
	return nil
}

func saveLog(dir, namespace string, l podLog) error {
	for _, name := range []string{namespace, l.Pod, l.Container} {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			return fmt.Errorf("--logs-dir: cannot use \"%s\" as a directory or file name", cleanLine(name))
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("--logs-dir: %w", err)
	}
	podDir := dir
	for _, name := range []string{namespace, l.Pod} {
		podDir = filepath.Join(podDir, name)
		if err := ensureDir(podDir); err != nil {
			return err
		}
	}
	file := l.Container + ".log"
	if l.Previous {
		file = l.Container + ".previous.log"
	}
	path := filepath.Join(podDir, file)
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("--logs-dir: %s is a symlink, refusing to write through it", path)
	}
	content := ""
	if len(l.full) > 0 {
		content = strings.Join(l.full, "\n") + "\n"
	}
	return writeFileAtomic(path, content)
}

// ensureDir creates path if it is missing and refuses a symlink or a file in its place.
func ensureDir(path string) error {
	fi, err := os.Lstat(path)
	switch {
	case os.IsNotExist(err):
		if err := os.Mkdir(path, 0o755); err != nil {
			return fmt.Errorf("--logs-dir: %w", err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("--logs-dir: %w", err)
	case fi.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("--logs-dir: %s is a symlink, refusing to write through it", path)
	case !fi.IsDir():
		return fmt.Errorf("--logs-dir: %s is not a directory", path)
	}
	return nil
}

// writeFileAtomic replaces path in one step so a reader never sees a half-written log.
func writeFileAtomic(path, content string) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".log-*")
	if err != nil {
		return fmt.Errorf("--logs-dir: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("--logs-dir: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("--logs-dir: %w", err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("--logs-dir: %w", err)
	}
	return nil
}
