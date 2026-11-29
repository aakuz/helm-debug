package cli

import (
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/spf13/cobra"
	"helm.sh/helm/v4/pkg/release/common"
	rspb "helm.sh/helm/v4/pkg/release/v1"

	"github.com/aakuz/helm-debug/internal/helm"
)

type stuckRow struct {
	Release   string    `json:"release"`
	Namespace string    `json:"namespace"`
	Revision  int       `json:"revision"`
	Status    string    `json:"status"`
	Updated   time.Time `json:"updated"`
	Fix       string    `json:"fix"`
}

type stuckResult struct {
	Scanned      int        `json:"scanned"`
	DecodeErrors int        `json:"decodeErrors,omitempty"`
	Releases     []stuckRow `json:"releases"`
}

func newStuckCommand(o *Options) *cobra.Command {
	var allNamespaces bool
	var olderThan time.Duration
	cmd := &cobra.Command{
		Use:   "stuck",
		Short: "Find releases stuck pending, uninstalling or with no deployed revision",
		Long: `Find releases that Helm cannot work with and print the command that fixes each
of them. Nothing is changed. Three states are reported:

  pending-install, pending-upgrade, pending-rollback
      The latest revision is pending ("another operation (install/upgrade/rollback)
      is in progress"). The fix rolls back to the last good revision, or uninstalls
      when there is none.
  uninstalling
      The latest revision is uninstalling: an uninstall was interrupted.
      The fix is helm uninstall. If it hangs on a hook, retry with
      helm uninstall --no-hooks; if it is stuck on finalizers, see
      helm-debug resources NAME.
  no-deployed-revision
      No revision of the release is deployed (all failed, or the history was kept
      by an uninstall), so helm upgrade fails. The fix is chosen in this order:
        1. helm rollback NAME REV, to the highest superseded revision. This
           restores a deployed revision so helm upgrade works again. It restores
           the config of that superseded revision, which may be older than the
           last one that ran.
        2. For a release uninstalled with --keep-history: a kubectl delete of its
           records (secret or configmap, as the storage driver). This only drops
           the stored history so the name can be reused cleanly. The objects are
           already gone, because Helm deletes them on uninstall even with
           --keep-history; only objects with helm.sh/resource-policy: keep
           survive, so check those with helm-debug lost-found after deleting the
           records. helm uninstall NAME on an already uninstalled release purges
           the same records.
        3. Otherwise helm uninstall, which removes the release and its objects.

--older-than applies to pending and uninstalling releases (no-deployed-revision
is a final state and is always shown).

Exits with code 2 when stuck releases are found.`,
		Example: `  helm-debug stuck -A
  helm-debug stuck -n prod --older-than 1h`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := o.NewClients(o)
			if err != nil {
				return err
			}
			ns := c.Namespace
			if allNamespaces {
				ns = ""
			}
			refs, err := c.Store.ListRefs(cmd.Context(), ns)
			if err != nil {
				return err
			}
			groups := map[string][]helm.Ref{}
			for _, r := range refs {
				key := r.Namespace + "/" + r.Release
				groups[key] = append(groups[key], r)
			}
			refs = helm.LatestOnly(refs)
			rows := make([]*stuckRow, len(refs))
			failed := make([]bool, len(refs))
			parallel(len(refs), o.Concurrency, func(i int) {
				rel, err := c.Store.Load(refs[i])
				if err != nil {
					slog.Debug("cannot decode release record", "namespace", refs[i].Namespace, "object", refs[i].Object, "error", err)
					failed[i] = true
					return
				}
				if rel.Info == nil {
					return
				}
				old := func(t time.Time) bool { return t.IsZero() || o.Now().Sub(t) >= olderThan }
				switch {
				case rel.Info.Status.IsPending():
					if !old(rel.Info.LastDeployed) {
						return
					}
					rows[i] = &stuckRow{
						Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version,
						Status: string(rel.Info.Status), Updated: rel.Info.LastDeployed,
						Fix: unlockCommand(c.Store, rel.Name, rel.Namespace, rel.Version),
					}
				case rel.Info.Status == common.StatusUninstalling:
					since := rel.Info.Deleted
					if since.IsZero() {
						since = rel.Info.LastDeployed
					}
					if !old(since) {
						return
					}
					rows[i] = &stuckRow{
						Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version,
						Status: string(rel.Info.Status), Updated: since,
						Fix: fmt.Sprintf("helm uninstall %s -n %s", rel.Name, rel.Namespace),
					}
				default:
					// Every other latest status (deployed, superseded, failed, uninstalled, unknown) is checked
					// for a deployed revision by noDeployedRow, which returns nil when one exists.
					rows[i] = noDeployedRow(c.Store, rel, groups[refs[i].Namespace+"/"+refs[i].Release])
				}
			})
			res := stuckResult{Scanned: len(refs), Releases: []stuckRow{}}
			for i := range refs {
				if rows[i] != nil {
					res.Releases = append(res.Releases, *rows[i])
				}
				if failed[i] {
					res.DecodeErrors++
				}
			}
			if err := o.print(res, func(w io.Writer) { printStuck(o, w, res) }); err != nil {
				return err
			}
			if len(res.Releases) > 0 {
				return ErrProblems
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&allNamespaces, "all-namespaces", "A", false, "Look for releases in all namespaces")
	cmd.Flags().DurationVar(&olderThan, "older-than", 5*time.Minute, "Ignore pending and uninstalling releases that changed more recently (they may still be running)")
	return cmd
}

// noDeployedRow reports rel (the latest revision of a release) when no revision of the release is deployed.
// It uses the status labels of the record refs and loads the history only when a label is missing or the
// fix may need the other revisions.
func noDeployedRow(store *helm.Store, rel *rspb.Release, refs []helm.Ref) *stuckRow {
	storageNs := refs[0].Namespace
	needHistory := false
	for _, r := range refs {
		if r.Status == string(common.StatusDeployed) {
			return nil
		}
		if r.Status == "" || r.Status == string(common.StatusSuperseded) {
			needHistory = true
		}
	}
	rels := []*rspb.Release{rel}
	if needHistory {
		if hist, err := store.History(rel.Name, storageNs); err == nil {
			rels = hist
		} else {
			slog.Debug("cannot load release history", "namespace", storageNs, "release", rel.Name, "error", err)
		}
		for _, r := range rels {
			if r.Info != nil && r.Info.Status == common.StatusDeployed {
				return nil
			}
		}
	}
	return &stuckRow{
		Release: rel.Name, Namespace: rel.Namespace, Revision: rel.Version,
		Status: "no-deployed-revision", Updated: rel.Info.LastDeployed,
		Fix: noDeployedFix(rels, store.Driver, storageNs),
	}
}

// noDeployedFix suggests how to get a release with no deployed revision back to a state Helm can upgrade.
func noDeployedFix(rels []*rspb.Release, driver, storageNamespace string) string {
	var latest, superseded *rspb.Release
	for _, r := range rels {
		if latest == nil || r.Version > latest.Version {
			latest = r
		}
		if r.Info != nil && r.Info.Status == common.StatusSuperseded && (superseded == nil || r.Version > superseded.Version) {
			superseded = r
		}
	}
	if latest == nil {
		return ""
	}
	if superseded != nil {
		return fmt.Sprintf("helm rollback %s %d -n %s", latest.Name, superseded.Version, latest.Namespace)
	}
	if latest.Info != nil && latest.Info.Status == common.StatusUninstalled {
		kind := "secret"
		if driver == helm.StorageConfigMap {
			kind = "configmap"
		}
		return fmt.Sprintf("kubectl delete %s -n %s -l owner=helm,name=%s", kind, storageNamespace, latest.Name)
	}
	return fmt.Sprintf("helm uninstall %s -n %s", latest.Name, latest.Namespace)
}

// unlockCommand suggests a rollback to the last good revision, or an uninstall when there is none.
func unlockCommand(store *helm.Store, name, namespace string, current int) string {
	if rels, err := store.History(name, namespace); err == nil {
		for _, r := range rels {
			if r.Version < current && r.Info != nil && (r.Info.Status == common.StatusDeployed || r.Info.Status == common.StatusSuperseded) {
				return fmt.Sprintf("helm rollback %s %d -n %s", name, r.Version, namespace)
			}
		}
	}
	return fmt.Sprintf("helm uninstall %s -n %s", name, namespace)
}

func printStuck(o *Options, w io.Writer, res stuckResult) {
	if len(res.Releases) == 0 {
		fmt.Fprintf(w, "No stuck releases among %d scanned\n", res.Scanned)
	} else {
		t := newTable(w)
		t.add("NAMESPACE", "RELEASE", "REVISION", "STATUS", "AGE", "FIX")
		for _, r := range res.Releases {
			age := ""
			if !r.Updated.IsZero() {
				age = formatAge(o.Now().Sub(r.Updated))
			}
			t.add(r.Namespace, r.Release, fmt.Sprint(r.Revision), o.paint(r.Status, statusColor(r.Status)), age, r.Fix)
		}
		t.flush()
	}
	if res.DecodeErrors > 0 {
		fmt.Fprintf(w, "\n%s %d release record(s) could not be decoded\n", o.paint("warning:", yellow), res.DecodeErrors)
	}
}
