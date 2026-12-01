package cli

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// Escapes for the CI log commands. A problem text comes from the cluster (pod reasons, log lines), so
// without them it could end a command early or start another one.

// azureEscape maps the characters the way CommandStringConvertor of azure-pipelines-agent does, which
// un-escapes the data with the same table. % is left alone: its escape %AZP25 is decoded only when the
// pipeline sets DECODE_PERCENTS, and would otherwise show up literally.
var azureEscape = strings.NewReplacer(";", "%3B", "\r", "%0D", "\n", "%0A", "]", "%5D")

// githubEscape is escapeData of actions/toolkit. strings.Replacer does not rescan its output, so the
// % that the other rules produce is not escaped twice.
var githubEscape = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")

// problemMessages lists what is wrong with the release, one text per problem, for --annotations.
// timedOut is the --wait timeout that passed with the release still unhealthy, or 0.
func (r *healthResult) problemMessages(timedOut time.Duration) []string {
	// Workloads first, then pods, as the tables of the normal output are ordered.
	var msgs []string
	if releaseProblem(r.Status) {
		msgs = append(msgs, fmt.Sprintf("release %s/%s is %s", r.Namespace, r.Release, r.Status))
	}
	for _, w := range r.Workloads {
		if w.Status != healthy {
			m := fmt.Sprintf("%s %s/%s is %s", w.Kind, w.Namespace, w.Name, w.Status)
			if w.Message != "" {
				m += ": " + w.Message
			}
			msgs = append(msgs, m)
		}
	}
	for _, w := range r.Workloads {
		for _, p := range w.Pods {
			m := fmt.Sprintf("pod %s/%s: %s (", w.Namespace, p.Name, p.Reason)
			if p.Container != "" {
				m += "container " + p.Container + ", "
			}
			msgs = append(msgs, m+fmt.Sprintf("%d restarts)", p.Restarts))
		}
	}
	if timedOut > 0 {
		msgs = append(msgs, fmt.Sprintf("timed out after %s waiting for release %s/%s", timedOut, r.Namespace, r.Release))
	}
	for _, m := range r.LogMatches {
		msgs = append(msgs, fmt.Sprintf("log line matched --fail-on-log in pod %s/%s container %s: %s", r.Namespace, m.Pod, m.Container, m.Line))
	}
	for i, m := range msgs {
		msgs[i] = cleanLine(m)
	}
	return msgs
}

// writeAnnotations prints the problems in the log command syntax of the CI. It prints nothing when
// there are none.
func writeAnnotations(w io.Writer, format string, msgs []string, now time.Time) {
	if len(msgs) == 0 {
		return
	}
	switch format {
	case "azure":
		for _, m := range msgs {
			fmt.Fprintf(w, "##vso[task.logissue type=error]%s\n", azureEscape.Replace(m))
		}
	case "github":
		for _, m := range msgs {
			fmt.Fprintf(w, "::error title=helm-debug::%s\n", githubEscape.Replace(m))
		}
	case "gitlab":
		// A collapsible section; the messages are plain text because GitLab has no command syntax in the log.
		fmt.Fprintf(w, "\x1b[0Ksection_start:%d:helm_debug_problems\r\x1b[0Khelm-debug: %d problem(s)\n", now.Unix(), len(msgs))
		for _, m := range msgs {
			fmt.Fprintf(w, "ERROR: %s\n", m)
		}
		fmt.Fprintf(w, "\x1b[0Ksection_end:%d:helm_debug_problems\r\x1b[0K\n", now.Unix())
	}
}
