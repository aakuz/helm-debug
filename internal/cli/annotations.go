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

// annotationWriters prints the problems in the log command syntax of each CI, by the --annotations value.
var annotationWriters = map[string]func(w io.Writer, msgs []string, now time.Time){
	"azure": func(w io.Writer, msgs []string, _ time.Time) {
		for _, m := range msgs {
			fmt.Fprintf(w, "##vso[task.logissue type=error]%s\n", azureEscape.Replace(m))
		}
	},
	"github": func(w io.Writer, msgs []string, _ time.Time) {
		for _, m := range msgs {
			fmt.Fprintf(w, "::error title=helm-debug::%s\n", githubEscape.Replace(m))
		}
	},
	"gitlab": func(w io.Writer, msgs []string, now time.Time) {
		// A collapsible section; the messages are plain text because GitLab has no command syntax in the log.
		fmt.Fprintf(w, "\x1b[0Ksection_start:%d:helm_debug_problems\r\x1b[0Khelm-debug: %d problem(s)\n", now.Unix(), len(msgs))
		for _, m := range msgs {
			fmt.Fprintf(w, "ERROR: %s\n", m)
		}
		fmt.Fprintf(w, "\x1b[0Ksection_end:%d:helm_debug_problems\r\x1b[0K\n", now.Unix())
	},
}

// writeAnnotations prints the problems in the log command syntax of the CI. It prints nothing when
// there are none or the format is empty.
func writeAnnotations(w io.Writer, format string, msgs []string, now time.Time) {
	if len(msgs) == 0 {
		return
	}
	if write := annotationWriters[format]; write != nil {
		write(w, msgs, now)
	}
}
