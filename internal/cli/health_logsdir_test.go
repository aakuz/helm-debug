package cli

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// logsDirFiles lists the regular files under dir as slash-separated paths relative to dir, sorted.
func logsDirFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

// logsDirRead returns the content of DIR/<parts...>, failing the test if it is missing.
func logsDirRead(t *testing.T, dir string, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{dir}, parts...)...))
	if err != nil {
		t.Fatalf("want a log file: %v (files: %v)", err, logsDirFiles(t, dir))
	}
	return string(b)
}

// logsDirSymlink creates link -> target, skipping the test where symlinks are not available.
func logsDirSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}
}

// logsDirPodCluster is a healthy release whose only pod runs the given containers, each with log text.
func logsDirPodCluster(t *testing.T, pod string, logs map[string]string) *cluster {
	c := healthCluster(t)
	c.deployment("web", 1, 1, 1, 1, 1, 1)
	c.statefulSet("db", 1, 1, 1)
	var names []string
	for name, text := range logs {
		names = append(names, name)
		c.setLog(pod+"/"+name, text)
	}
	slices.Sort(names)
	c.containers(pod, "web", names...)
	return c
}

func TestHealthLogsDirValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string // DIR is appended to a --logs-dir flag unless dirArg is false
		dirArg  bool
		exact   string
		noUnkwn bool // the error must be about the value, not an unknown flag
	}{
		{"without a logs flag", []string{"--logs-dir"}, true, "--logs-dir requires --logs or --all-logs", false},
		{"without a logs flag under wait", []string{"--wait", "--logs-dir"}, true, "--logs-dir requires --logs or --all-logs", false},
		{"empty value", []string{"--logs", "3", "--logs-dir="}, false, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "out")
			args := append([]string{"health", "web"}, tt.args...)
			if tt.dirArg {
				args = append(args, dir)
			}
			c := logsCluster(t)
			clientsCalls := 0
			o := NewOptions()
			o.Out, o.ErrOut, o.Now = &bytes.Buffer{}, &bytes.Buffer{}, func() time.Time { return now }
			o.NewClients = func(*Options) (*Clients, error) {
				clientsCalls++
				return c.clients("prod"), nil
			}
			o.Sleep = func(context.Context, time.Duration) error {
				t.Error("slept despite invalid flags")
				return nil
			}
			cmd := NewRootCommand(o)
			cmd.SetArgs(args)
			err := cmd.ExecuteContext(context.Background())
			if err == nil || errors.Is(err, ErrProblems) {
				t.Fatalf("want a validation error, got %v", err)
			}
			if tt.exact != "" && err.Error() != tt.exact {
				t.Errorf("error = %q, want %q", err.Error(), tt.exact)
			}
			if !strings.Contains(err.Error(), "--logs-dir") {
				t.Errorf("error %q does not name --logs-dir", err.Error())
			}
			if tt.noUnkwn && strings.Contains(err.Error(), "unknown flag") {
				t.Errorf("--logs-dir must be a known flag: %v", err)
			}
			if clientsCalls != 0 || len(c.logCalls) != 0 {
				t.Errorf("validation must happen before cluster access: %d client builds, log requests %v", clientsCalls, c.logCalls)
			}
			if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("DIR must not be created on a validation error: %v", err)
			}
		})
	}
}

func TestHealthLogsDirAllLogsWritesEveryContainer(t *testing.T) {
	t.Parallel()
	c := logsCluster(t)
	c.setLog("web-ccc/main", "healthy replica log\n")
	dir := t.TempDir()
	_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
	wantProblems(t, err, true)
	want := []string{"prod/web-aaa/main.previous.log", "prod/web-ccc/main.log", "prod/web-ddd/main.log"}
	if got := logsDirFiles(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v (never-started web-bbb has no log)", got, want)
	}
	for _, f := range []struct{ pod, file, want string }{
		{"web-aaa", "main.previous.log", "starting\npanic: no database\n"},
		{"web-ccc", "main.log", "healthy replica log\n"},
		{"web-ddd", "main.log", "listening on :8080\nreadiness probe failed\n"},
	} {
		if got := logsDirRead(t, dir, "prod", f.pod, f.file); got != f.want {
			t.Errorf("%s/%s = %q, want %q", f.pod, f.file, got, f.want)
		}
	}
}

func TestHealthLogsDirSeveralContainersOfOnePod(t *testing.T) {
	t.Parallel()
	c := logsDirPodCluster(t, "web-1", map[string]string{"app": "app 1\napp 2", "sidecar": "proxy ready\n", "idle": ""})
	dir := t.TempDir()
	_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
	wantProblems(t, err, false)
	want := []string{"prod/web-1/app.log", "prod/web-1/idle.log", "prod/web-1/sidecar.log"}
	if got := logsDirFiles(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	if got := logsDirRead(t, dir, "prod", "web-1", "app.log"); got != "app 1\napp 2\n" {
		t.Errorf("app.log = %q, want lines joined with a trailing newline", got)
	}
	if got := logsDirRead(t, dir, "prod", "web-1", "sidecar.log"); got != "proxy ready\n" {
		t.Errorf("sidecar.log = %q", got)
	}
	if got := logsDirRead(t, dir, "prod", "web-1", "idle.log"); got != "" {
		t.Errorf("an empty log must give an empty file, got %q", got)
	}
}

func TestHealthLogsDirLogsOnlyProblemPods(t *testing.T) {
	t.Parallel()
	c := logsCluster(t)
	c.setLog("web-ccc/main", "healthy replica log\n")
	dir := t.TempDir()
	_, err := run(t, c, "prod", "health", "web", "--logs", "2", "--logs-dir", dir)
	wantProblems(t, err, true)
	want := []string{"prod/web-aaa/main.previous.log", "prod/web-ddd/main.log"}
	if got := logsDirFiles(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want only the containers --logs selects: %v", got, want)
	}
}

func TestHealthLogsDirKeepsWholeLogButPrintsTail(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", maxLogLine+100)
	text := "alpha\nbravo\ncharlie\n\x1b[31mdelta\x1b[0m \u202eend\r\n" + long + "\n"
	c := logsDirPodCluster(t, "web-1", map[string]string{"app": text})
	dir := t.TempDir()
	out, err := run(t, c, "prod", "health", "web", "--all-logs", "2", "--logs-dir", dir)
	wantProblems(t, err, false)
	wantFile := "alpha\nbravo\ncharlie\ndelta end\n" + long + "\n"
	if got := logsDirRead(t, dir, "prod", "web-1", "app.log"); got != wantFile {
		t.Errorf("file = %q, want the whole sanitised log without cutting long lines: %q", got, wantFile)
	}
	if strings.Contains(out, "alpha") || strings.Contains(out, "bravo") || strings.Contains(out, "charlie") {
		t.Errorf("stdout must show only the last 2 lines:\n%s", out)
	}
	if !strings.Contains(out, "delta end") || !strings.Contains(out, long[:maxLogLine]+"…") || strings.Contains(out, long[:maxLogLine+1]) {
		t.Errorf("stdout must show the last 2 lines, the long one cut at %d runes:\n%s", maxLogLine, out)
	}
	if strings.ContainsRune(out, '\x1b') || strings.ContainsRune(out, '\u202e') {
		t.Errorf("stdout must be sanitised:\n%q", out)
	}
}

func TestHealthLogsDirFileIsSanitised(t *testing.T) {
	t.Parallel()
	c := logsDirPodCluster(t, "web-1", map[string]string{"app": "\x1b]0;pwned\x07\x1b[31mERROR\x1b[0m a\x00b\u200bc\tend\r\n"})
	dir := t.TempDir()
	_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
	wantProblems(t, err, false)
	if got := logsDirRead(t, dir, "prod", "web-1", "app.log"); got != "ERROR abc\tend\n" {
		t.Fatalf("file = %q, want escape sequences and control characters removed", got)
	}
}

func TestHealthLogsDirRequestsWholeLog(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		logsDir  bool
		wantTail int64
	}{
		{"with logs-dir the whole log is read", true, 0},
		{"without logs-dir the tail is read", false, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := logsCluster(t)
			c.setLog("web-ccc/main", "healthy replica log\n")
			args := []string{"health", "web", "--logs", "3", "--all-logs", "3"}
			if tt.logsDir {
				args = append(args, "--logs-dir", t.TempDir())
			}
			_, err := run(t, c, "prod", args...)
			wantProblems(t, err, true)
			if len(c.logTails) != 3 {
				t.Fatalf("log requests = %v, want 3 containers", c.logTails)
			}
			for key, tail := range c.logTails {
				if tail != tt.wantTail {
					t.Errorf("%s: tail = %d, want %d", key, tail, tt.wantTail)
				}
			}
			if len(c.logCalls) != 3 {
				t.Errorf("each container log must be read once per poll, got %v", c.logCalls)
			}
		})
	}
}

func TestHealthLogsDirDoesNotChangeOutput(t *testing.T) {
	t.Parallel()
	// every fake log has at most 2 lines, so the output without the flag is the true last-2-lines view
	tests := []struct {
		name string
		args []string
	}{
		{"logs", []string{"--logs", "2"}},
		{"all-logs", []string{"--all-logs", "2"}},
		{"logs and all-logs", []string{"--logs", "2", "--all-logs", "5"}},
		{"json", []string{"--logs", "2", "-o", "json"}},
		{"yaml", []string{"--all-logs", "2", "-o", "yaml"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			newC := func() *cluster {
				c := logsCluster(t)
				c.setLog("web-ccc/main", "healthy replica log\n")
				return c
			}
			args := append([]string{"health", "web"}, tt.args...)
			want, err := run(t, newC(), "prod", args...)
			wantProblems(t, err, true)
			got, err := run(t, newC(), "prod", append(args, "--logs-dir", t.TempDir())...)
			wantProblems(t, err, true)
			if got != want {
				t.Fatalf("--logs-dir changed the output\n--- without\n%s\n--- with\n%s", want, got)
			}
		})
	}
}

func TestHealthLogsDirWaitDoesNotChangeOutput(t *testing.T) {
	t.Parallel()
	for _, extra := range [][]string{nil, {"--tail"}} {
		t.Run(strings.Join(append([]string{"wait"}, extra...), " "), func(t *testing.T) {
			t.Parallel()
			do := func(more ...string) waitRun {
				c := recoveringCluster(t)
				return runWait(t, c, func(n int, cl *Clients) {
					switch n {
					case 1:
						setDeployment(t, cl, deploymentDoc("web", 3, 3, 3, 3, 2, 2))
						c.setLog("web-aaa/main!previous", "connection refused\n")
					case 2:
						setDeployment(t, cl, deploymentDoc("web", 3, 3, 3, 3, 3, 3))
						deletePod(t, cl, "web-aaa")
					}
				}, append(append([]string{"health", "web", "--wait", "--logs", "2"}, extra...), more...)...)
			}
			want := do()
			wantProblems(t, want.err, false)
			got := do("--logs-dir", t.TempDir())
			wantProblems(t, got.err, false)
			if got.out != want.out {
				t.Fatalf("--logs-dir changed the output\n--- without\n%s\n--- with\n%s", want.out, got.out)
			}
		})
	}
}

func TestHealthLogsDirCreatesMissingDir(t *testing.T) {
	t.Parallel()
	c := logsDirPodCluster(t, "web-1", map[string]string{"app": "hello\n"})
	dir := filepath.Join(t.TempDir(), "a", "b", "logs")
	_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
	wantProblems(t, err, false)
	if got := logsDirRead(t, dir, "prod", "web-1", "app.log"); got != "hello\n" {
		t.Fatalf("app.log = %q", got)
	}
}

func TestHealthLogsDirMayBeASymlink(t *testing.T) {
	t.Parallel()
	c := logsDirPodCluster(t, "web-1", map[string]string{"app": "hello\n"})
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "link")
	logsDirSymlink(t, realDir, link)
	_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", link)
	wantProblems(t, err, false)
	if got := logsDirRead(t, realDir, "prod", "web-1", "app.log"); got != "hello\n" {
		t.Fatalf("app.log = %q", got)
	}
}

func TestHealthLogsDirRejectsBadNames(t *testing.T) {
	t.Parallel()
	// The namespace comes from the release and cannot be made bad with the fake, so pod and container
	// names are tested. The release is healthy and the bad pod is its only pod.
	tests := []struct {
		name, pod, container, bad string
	}{
		{"pod with a backslash", `web\evil`, "app", `web\evil`},
		{"pod with a slash", "x/../../escape", "app", "x/../../escape"},
		{"pod dot dot", "..", "app", ".."},
		{"pod dot", ".", "app", "."},
		{"container with a slash", "web-1", "../../escape", "../../escape"},
		{"container with a backslash", "web-1", `a\b`, `a\b`},
		{"container dot dot", "web-1", "..", ".."},
		{"container dot", "web-1", ".", "."},
		{"empty container", "web-1", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			newC := func() *cluster {
				c := healthCluster(t)
				c.deployment("web", 1, 1, 1, 1, 1, 1)
				c.statefulSet("db", 1, 1, 1)
				c.podWithStatus(tt.pod, "web", "  phase: Running\n  conditions: [{type: Ready, status: \"True\"}]\n  containerStatuses:\n"+
					"  - {name: \""+strings.ReplaceAll(tt.container, `\`, `\\`)+"\", ready: true, restartCount: 0, state: {running: {startedAt: \"2026-10-18T10:00:00Z\"}}}\n")
				c.setLog(tt.pod+"/"+tt.container, "secret line\n")
				return c
			}
			// precondition: the fake represents the name and the log is read without --logs-dir
			pre := newC()
			if _, err := run(t, pre, "prod", "health", "web", "--all-logs", "5"); err != nil {
				t.Fatalf("precondition: %v", err)
			}
			if want := "prod/" + tt.pod + "/" + tt.container; !slices.Contains(pre.logCalls, want) {
				t.Fatalf("precondition: log requests %v, want %q", pre.logCalls, want)
			}

			tmp := t.TempDir()
			dir := filepath.Join(tmp, "a", "b", "logs")
			c := newC()
			_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
			if err == nil || errors.Is(err, ErrProblems) {
				t.Fatalf("want an error about the name %q, got %v", tt.bad, err)
			}
			if strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("--logs-dir must be a known flag: %v", err)
			}
			if !strings.Contains(err.Error(), tt.bad) && !strings.Contains(err.Error(), `"`+tt.bad+`"`) {
				t.Errorf("error %q does not mention the bad name %q", err.Error(), tt.bad)
			}
			if files := logsDirFiles(t, tmp); len(files) != 0 {
				t.Errorf("no log file may be written for a bad name, got %v", files)
			}
		})
	}
}

func TestHealthLogsDirRefusesSymlinks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		link []string // path of the symlink under DIR
		file bool     // the symlink points at a file instead of a directory
	}{
		{"namespace directory", []string{"prod"}, false},
		{"pod directory", []string{"prod", "web-1"}, false},
		{"log file", []string{"prod", "web-1", "app.log"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := logsDirPodCluster(t, "web-1", map[string]string{"app": "secret line\n"})
			tmp := t.TempDir()
			dir := filepath.Join(tmp, "logs")
			outside := filepath.Join(tmp, "outside")
			if err := os.MkdirAll(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			const keep = "do not touch\n"
			target := outside
			if tt.file {
				target = filepath.Join(outside, "victim.txt")
			}
			if err := os.WriteFile(filepath.Join(outside, "victim.txt"), []byte(keep), 0o644); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(append([]string{dir}, tt.link...)...)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			logsDirSymlink(t, target, link)

			_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("want an error about the symlink, got %v", err)
			}
			if got := logsDirFiles(t, outside); !slices.Equal(got, []string{"victim.txt"}) {
				t.Errorf("files outside DIR = %v, want only victim.txt", got)
			}
			if b, err := os.ReadFile(filepath.Join(outside, "victim.txt")); err != nil || string(b) != keep {
				t.Errorf("symlink target changed: %q, %v", b, err)
			}
			if fi, err := os.Lstat(link); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
				t.Errorf("the symlink must be left in place: %v", err)
			}
		})
	}
}

func TestHealthLogsDirReadErrorWritesNoFile(t *testing.T) {
	t.Parallel()
	c := logsDirPodCluster(t, "web-1", map[string]string{"app": "fine\n", "sidecar": "fine\n"})
	c.logErrors = map[string]string{"web-1/app": "pod is not available"}
	dir := t.TempDir()
	out, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
	wantProblems(t, err, false)
	if got, want := logsDirFiles(t, dir), []string{"prod/web-1/sidecar.log"}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v (no file for a log that could not be read)", got, want)
	}
	if !strings.Contains(out, "pod is not available") {
		t.Errorf("the read error is still printed:\n%s", out)
	}
}

func TestHealthLogsDirWaitTailAccumulates(t *testing.T) {
	t.Parallel()
	c := healthCluster(t)
	c.deployment("web", 1, 1, 2, 2, 1, 1) // not rolled out yet: the first poll is not the last
	c.statefulSet("db", 1, 1, 1)
	c.containers("web-1", "web", "app")
	c.setLog("web-1/app", "A\nB\n")
	dir := t.TempDir()
	r := runWait(t, c, func(n int, cl *Clients) {
		if n == 1 {
			if got := logsDirRead(t, dir, "prod", "web-1", "app.log"); got != "A\nB\n" {
				t.Errorf("after the first poll app.log = %q, want %q", got, "A\nB\n")
			}
			c.setLog("web-1/app", "A\nB\nC\n")
			setDeployment(t, cl, deploymentDoc("web", 1, 1, 2, 2, 2, 2))
		}
	}, "health", "web", "--wait", "--tail", "--all-logs", "5", "--logs-dir", dir)
	wantProblems(t, r.err, false)
	if len(r.sleeps) != 1 {
		t.Fatalf("want 2 polls, got %d pauses:\n%s", len(r.sleeps), r.out)
	}
	if got := logsDirRead(t, dir, "prod", "web-1", "app.log"); got != "A\nB\nC\n" {
		t.Fatalf("app.log = %q, want every line exactly once", got)
	}
}

func TestHealthLogsDirKeepsFileOfPodThatDisappears(t *testing.T) {
	t.Parallel()
	c := recoveringCluster(t)
	dir := t.TempDir()
	r := runWait(t, c, func(n int, cl *Clients) {
		if n == 1 {
			setDeployment(t, cl, deploymentDoc("web", 3, 3, 3, 3, 3, 3))
			deletePod(t, cl, "web-aaa")
		}
	}, "health", "web", "--wait", "--logs", "2", "--logs-dir", dir)
	wantProblems(t, r.err, false)
	if len(r.sleeps) != 1 {
		t.Fatalf("want 2 polls, got %d pauses:\n%s", len(r.sleeps), r.out)
	}
	if got := logsDirRead(t, dir, "prod", "web-aaa", "main.previous.log"); got != "starting\npanic: no database\n" {
		t.Fatalf("the file of a pod seen during the wait must stay, got %q", got)
	}
}

func TestHealthLogsDirPrivateModes(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not meaningful on Windows")
	}
	c := logsDirPodCluster(t, "web-1", map[string]string{"app": "secret line\n"})
	dir := filepath.Join(t.TempDir(), "a", "logs") // not yet existing, so the command creates it
	_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
	wantProblems(t, err, false)
	// the logs can hold secrets, so the output is private like snapshot and manifests output
	for _, p := range []struct {
		path string
		want fs.FileMode
	}{
		{dir, 0o700},
		{filepath.Join(dir, "prod"), 0o700},
		{filepath.Join(dir, "prod", "web-1"), 0o700},
		{filepath.Join(dir, "prod", "web-1", "app.log"), 0o600},
	} {
		fi, err := os.Lstat(p.path)
		if err != nil {
			t.Errorf("%s: %v", p.path, err)
			continue
		}
		if got := fi.Mode().Perm(); got != p.want {
			t.Errorf("%s: mode = %#o, want %#o", p.path, got, p.want)
		}
	}
}

func TestHealthLogsDirErrorsAreRelative(t *testing.T) {
	t.Parallel()
	c := logsDirPodCluster(t, "web-1", map[string]string{"app": "secret line\n"})
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "logs")
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "prod", "web-1")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	logsDirSymlink(t, outside, link)

	_, err := run(t, c, "prod", "health", "web", "--all-logs", "5", "--logs-dir", dir)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("want an error about the symlink, got %v", err)
	}
	if want := filepath.Join("prod", "web-1"); !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not name the path %q relative to DIR", err.Error(), want)
	}
	if strings.Contains(err.Error(), tmp) {
		t.Errorf("error %q must not contain the absolute DIR path %q", err.Error(), tmp)
	}
}
