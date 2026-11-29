package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	"helm.sh/helm/v4/pkg/chart/common/util"
	rspb "helm.sh/helm/v4/pkg/release/v1"

	"github.com/aakuz/helm-debug/internal/helm"
)

func newValuesCommand(o *Options) *cobra.Command {
	var revision int
	var all bool
	var outputFile string
	var unknown bool
	cmd := &cobra.Command{
		Use:   "values RELEASE",
		Short: "Show user-supplied or computed values of a release revision",
		Long: `Show the values stored in a release revision, newest revision by default.

By default only the user-supplied values (release.config) are printed as plain YAML, ready for
helm upgrade -f or helm template -f. With --all the chart defaults merged with the user values
are printed, like helm get values --all. Use -o json for JSON.

Values may contain secrets: a warning is printed to stderr and values are never logged.

With --unknown the user-supplied keys are compared with the chart defaults and values.schema.json
stored in the release record, and keys the chart does not define (typos, removed keys) are listed
without their values. The check is offline and cannot prove that templates use a key. Keys of
subcharts are not checked, because their defaults are not stored in the release record. Exit code 2
when unknown keys are found.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if revision < 0 {
				return fmt.Errorf("invalid revision %d: must not be negative", revision)
			}
			if unknown && all {
				return errors.New("--unknown cannot be combined with --all")
			}
			if unknown && outputFile != "" {
				return errors.New("--unknown cannot be combined with --output-file")
			}
			c, err := o.NewClients(o)
			if err != nil {
				return err
			}
			rel, err := c.Store.Revision(args[0], c.Namespace, revision)
			if err != nil {
				return err
			}
			if unknown {
				return reportUnknown(o, rel)
			}
			vals := rel.Config
			if all && rel.Chart != nil {
				if vals, err = util.CoalesceValues(rel.Chart, rel.Config); err != nil {
					return err
				}
			}
			if vals == nil {
				vals = map[string]any{}
			}
			b, err := encodeValues(o.Output, vals)
			if err != nil {
				return err
			}
			fmt.Fprintln(o.ErrOut, "Warning: values may contain secrets; handle the output with care")
			if outputFile != "" {
				return writePrivateFile(outputFile, b)
			}
			_, err = o.Out.Write(b)
			return err
		},
	}
	cmd.Flags().IntVarP(&revision, "revision", "r", 0, "Release revision to inspect (default: latest)")
	cmd.Flags().BoolVar(&all, "all", false, "Show computed values: chart defaults merged with user-supplied values")
	cmd.Flags().StringVar(&outputFile, "output-file", "", "Write values to this file (mode 0600) instead of stdout")
	cmd.Flags().BoolVar(&unknown, "unknown", false, "Report user-supplied keys the chart does not define (typos, removed keys)")
	return cmd
}

// unknownReport is the -o json/yaml shape of values --unknown; the slices are never nil so consumers see [].
type unknownReport struct {
	Release   string            `json:"release"`
	Namespace string            `json:"namespace"`
	Revision  int               `json:"revision"`
	Unknown   []helm.UnknownKey `json:"unknown"`
	Skipped   []string          `json:"skipped"`
}

// reportUnknown prints key paths only: values may be secrets and the point is to name the typo, not echo it.
func reportUnknown(o *Options, rel *rspb.Release) error {
	if rel.Chart == nil {
		return errors.New("release record has no chart")
	}
	unknown, skipped, err := helm.UnknownValues(rel.Chart, rel.Config)
	if err != nil {
		return err
	}
	rep := unknownReport{Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version, Unknown: unknown, Skipped: skipped}
	if err := o.print(rep, func(w io.Writer) {
		if len(unknown) == 0 {
			fmt.Fprintf(w, "No unknown keys in %s revision %d\n", rel.Name, rel.Version)
		} else {
			t := newTable(w)
			t.add("KEY", "HINT")
			for _, u := range unknown {
				t.add(u.Path, u.Hint)
			}
			t.flush()
		}
		fmt.Fprintln(w)
		if len(skipped) > 0 {
			fmt.Fprintln(w, o.paint("not checked:", yellow), strings.Join(skipped, ", "), "(subchart defaults are not stored in the release record)")
		}
		fmt.Fprintln(w, o.paint("note:", yellow), "offline check; a key the chart defines may still be unused by its templates")
	}); err != nil {
		return err
	}
	if len(unknown) > 0 {
		return ErrProblems
	}
	return nil
}

// encodeValues renders JSON for -o json and plain YAML otherwise, so the default output is a usable values file.
func encodeValues(format string, vals map[string]any) ([]byte, error) {
	if format == "json" {
		b, err := json.MarshalIndent(vals, "", "  ")
		return append(b, '\n'), err
	}
	return yaml.Marshal(vals)
}

// writePrivateFile enforces 0600 even when the file already exists, since os.WriteFile only applies the mode on creation.
func writePrivateFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
