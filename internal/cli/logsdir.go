package cli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// saveLogs writes the whole log of every container that was read to dir/<namespace>/<pod>/<container>.log.
// Namespace, pod and container names come from the cluster and the logs may hold secrets, so names are
// checked, directories are private, and every operation goes through an os.Root: it cannot leave dir even
// if a directory is swapped for a symlink after the check. Errors name paths relative to dir.
func saveLogs(dir string, workloads []workloadHealth) error {
	if err := writeLogs(dir, workloads); err != nil {
		return fmt.Errorf("--logs-dir: %w", err)
	}
	return nil
}

func writeLogs(dir string, workloads []workloadHealth) error {
	var root *os.Root
	for _, w := range workloads {
		for _, l := range w.Logs {
			if l.Error != "" {
				continue
			}
			// validate before anything is created
			for _, name := range []string{w.Namespace, l.Pod, l.Container} {
				if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
					return fmt.Errorf("cannot use \"%s\" as a directory or file name", cleanLine(name))
				}
			}
			if root == nil {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					return err
				}
				r, err := os.OpenRoot(dir)
				if err != nil {
					return err
				}
				defer func() { _ = r.Close() }()
				root = r
			}
			if err := saveLog(root, w.Namespace, l); err != nil {
				return err
			}
		}
	}
	return nil
}

func saveLog(root *os.Root, namespace string, l podLog) error {
	podDir := filepath.Join(namespace, l.Pod)
	for _, d := range []string{namespace, podDir} {
		if err := ensureDir(root, d); err != nil {
			return err
		}
	}
	file := l.Container + ".log"
	if l.Previous {
		file = l.Container + ".previous.log"
	}
	path := filepath.Join(podDir, file)
	if fi, err := root.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink, refusing to write through it", cleanLine(path))
	}
	content := ""
	if len(l.full) > 0 {
		content = strings.Join(l.full, "\n") + "\n"
	}
	return writeFileAtomic(root, podDir, path, l.Container, content)
}

// ensureDir creates the relative directory path if it is missing and refuses a symlink or a file in its place.
func ensureDir(root *os.Root, path string) error {
	fi, err := root.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := root.Mkdir(path, 0o700); err != nil {
			return errors.New(cleanLine(err.Error()))
		}
		return nil
	case err != nil:
		return errors.New(cleanLine(err.Error()))
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symlink, refusing to write through it", cleanLine(path))
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", cleanLine(path))
	}
	return nil
}

// writeFileAtomic replaces path in one step so a reader never sees a half-written log.
func writeFileAtomic(root *os.Root, podDir, path, container, content string) (err error) {
	var b [4]byte
	if _, err = rand.Read(b[:]); err != nil {
		return err
	}
	tmp := filepath.Join(podDir, "."+container+".log."+hex.EncodeToString(b[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New(cleanLine(err.Error()))
	}
	defer func() {
		if err != nil {
			_ = root.Remove(tmp)
		}
	}()
	if _, err = f.WriteString(content); err != nil {
		_ = f.Close()
		return errors.New(cleanLine(err.Error()))
	}
	if err = f.Close(); err != nil {
		return errors.New(cleanLine(err.Error()))
	}
	if err = root.Rename(tmp, path); err != nil {
		return errors.New(cleanLine(err.Error()))
	}
	return nil
}
