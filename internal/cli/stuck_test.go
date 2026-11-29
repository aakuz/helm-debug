package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/release/common"
	rspb "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/aakuz/helm-debug/internal/helm"
)

// stuckRecord builds a release record with explicit timestamps, unlike cluster.release which derives them from the version.
func stuckRecord(name, ns string, version int, status common.Status, lastDeployed, deleted time.Time) *rspb.Release {
	return &rspb.Release{
		Name: name, Namespace: ns, Version: version, Manifest: simpleManifest,
		Info: &rspb.Info{Status: status, LastDeployed: lastDeployed, Deleted: deleted},
	}
}

// writeRecord stores rel as a Secret record in storageNs, with the labels Helm sets.
func writeRecord(t *testing.T, c *cluster, storageNs string, rel *rspb.Release) {
	t.Helper()
	key := fmt.Sprintf("sh.helm.release.v1.%s.v%d", rel.Name, rel.Version)
	if err := driver.NewSecrets(c.kube.CoreV1().Secrets(storageNs)).Create(key, rel); err != nil {
		t.Fatal(err)
	}
}

// stripStatusLabel removes only the "status" label, as on records written by old Helm versions or edited by hand.
func stripStatusLabel(t *testing.T, c *cluster, storageNs, name string, version int) {
	t.Helper()
	secrets := c.kube.CoreV1().Secrets(storageNs)
	key := fmt.Sprintf("sh.helm.release.v1.%s.v%d", name, version)
	s, err := secrets.Get(context.Background(), key, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(s.Labels, "status")
	if _, err := secrets.Update(context.Background(), s, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func decodeStuck(t *testing.T, out string) stuckResult {
	t.Helper()
	var res stuckResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	return res
}

// ago is a point in time relative to the frozen test clock.
func ago(d time.Duration) time.Time { return now.Add(-d) }

// hoursOld is the LastDeployed that cluster.release gives a version.
func hoursOld(version int) time.Time { return ago(time.Duration(10-version) * time.Hour) }

func TestStuckNewStates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		setup    func(t *testing.T, c *cluster)
		ns       string
		args     []string
		problems bool
		want     []stuckRow
	}{
		{
			name: "uninstalling latest revision",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusSuperseded, simpleManifest)
				writeRecord(t, c, "prod", stuckRecord("app", "prod", 2, common.StatusUninstalling, ago(9*time.Hour), ago(time.Hour)))
			},
			problems: true,
			want:     []stuckRow{{"app", "prod", 2, "uninstalling", ago(time.Hour), "helm uninstall app -n prod"}},
		},
		{
			name: "uninstalling deleted recently is hidden by the default older-than",
			setup: func(_ *testing.T, c *cluster) {
				writeRecord(t, c, "prod", stuckRecord("app", "prod", 1, common.StatusUninstalling, ago(9*time.Hour), ago(time.Minute)))
			},
			problems: false,
			want:     nil,
		},
		{
			name: "uninstalling deleted recently is shown with older-than 0s",
			setup: func(_ *testing.T, c *cluster) {
				writeRecord(t, c, "prod", stuckRecord("app", "prod", 1, common.StatusUninstalling, ago(9*time.Hour), ago(time.Minute)))
			},
			args:     []string{"--older-than", "0s"},
			problems: true,
			want:     []stuckRow{{"app", "prod", 1, "uninstalling", ago(time.Minute), "helm uninstall app -n prod"}},
		},
		{
			name: "uninstalling exactly older-than old is shown",
			setup: func(_ *testing.T, c *cluster) {
				writeRecord(t, c, "prod", stuckRecord("app", "prod", 1, common.StatusUninstalling, ago(9*time.Hour), ago(time.Hour)))
			},
			args:     []string{"--older-than", "1h"},
			problems: true,
			want:     []stuckRow{{"app", "prod", 1, "uninstalling", ago(time.Hour), "helm uninstall app -n prod"}},
		},
		{
			name: "uninstalling deleted 1h ago is hidden by older-than 2h",
			setup: func(_ *testing.T, c *cluster) {
				writeRecord(t, c, "prod", stuckRecord("app", "prod", 1, common.StatusUninstalling, ago(9*time.Hour), ago(time.Hour)))
			},
			args:     []string{"--older-than", "2h"},
			problems: false,
			want:     nil,
		},
		{
			name: "uninstalling without deletion time ages from last deployed",
			setup: func(_ *testing.T, c *cluster) {
				writeRecord(t, c, "prod", stuckRecord("app", "prod", 1, common.StatusUninstalling, ago(9*time.Hour), time.Time{}))
			},
			problems: true,
			want:     []stuckRow{{"app", "prod", 1, "uninstalling", ago(9 * time.Hour), "helm uninstall app -n prod"}},
		},
		{
			name: "uninstalling without deletion time deployed recently is hidden",
			setup: func(_ *testing.T, c *cluster) {
				writeRecord(t, c, "prod", stuckRecord("app", "prod", 1, common.StatusUninstalling, ago(time.Minute), time.Time{}))
			},
			problems: false,
			want:     nil,
		},
		{
			name: "all revisions failed",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusFailed, simpleManifest)
				c.release("app", "prod", 2, common.StatusFailed, simpleManifest)
			},
			problems: true,
			want:     []stuckRow{{"app", "prod", 2, "no-deployed-revision", hoursOld(2), "helm uninstall app -n prod"}},
		},
		{
			name: "failed latest rolls back to the highest superseded revision",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusSuperseded, simpleManifest)
				c.release("app", "prod", 2, common.StatusSuperseded, simpleManifest)
				c.release("app", "prod", 3, common.StatusFailed, simpleManifest)
			},
			problems: true,
			want:     []stuckRow{{"app", "prod", 3, "no-deployed-revision", hoursOld(3), "helm rollback app 2 -n prod"}},
		},
		{
			name: "uninstalled with kept history deletes the secret records",
			setup: func(_ *testing.T, c *cluster) {
				writeRecord(t, c, "prod", stuckRecord("app", "prod", 1, common.StatusUninstalled, ago(9*time.Hour), ago(time.Hour)))
			},
			problems: true,
			want:     []stuckRow{{"app", "prod", 1, "no-deployed-revision", ago(9 * time.Hour), "kubectl delete secret -n prod -l owner=helm,name=app"}},
		},
		{
			name: "records stored in another namespace",
			setup: func(_ *testing.T, c *cluster) {
				c.releaseStoredIn("helm-store", "app", "prod", 1, common.StatusUninstalled, simpleManifest, nil)
				c.releaseStoredIn("helm-store", "gone", "prod", 1, common.StatusUninstalling, simpleManifest, nil)
				c.releaseStoredIn("helm-store", "web", "prod", 1, common.StatusFailed, simpleManifest, nil)
			},
			ns:       "helm-store",
			problems: true,
			want: []stuckRow{
				{"app", "prod", 1, "no-deployed-revision", hoursOld(1), "kubectl delete secret -n helm-store -l owner=helm,name=app"},
				{"gone", "prod", 1, "uninstalling", hoursOld(1), "helm uninstall gone -n prod"},
				{"web", "prod", 1, "no-deployed-revision", hoursOld(1), "helm uninstall web -n prod"},
			},
		},
		{
			name: "no deployed revision is not filtered by older-than",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 9, common.StatusFailed, simpleManifest) // 1h old
			},
			args:     []string{"--older-than", "10h"},
			problems: true,
			want:     []stuckRow{{"app", "prod", 9, "no-deployed-revision", hoursOld(9), "helm uninstall app -n prod"}},
		},
		{
			name: "deployed revision older than a failed latest is not reported",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusDeployed, simpleManifest)
				c.release("app", "prod", 2, common.StatusFailed, simpleManifest)
			},
			problems: false,
			want:     nil,
		},
		{
			name: "healthy release is not reported",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusSuperseded, simpleManifest)
				c.release("app", "prod", 2, common.StatusDeployed, simpleManifest)
			},
			problems: false,
			want:     nil,
		},
		{
			name: "pending-install first revision is reported once",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusPendingInstall, simpleManifest)
			},
			problems: true,
			want:     []stuckRow{{"app", "prod", 1, "pending-install", hoursOld(1), "helm uninstall app -n prod"}},
		},
		{
			name: "recent pending-install without a deployed revision is not reported at all",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 10, common.StatusPendingInstall, simpleManifest) // LastDeployed = now
			},
			problems: false,
			want:     nil,
		},
		{
			name: "deployed revision without status label is found in history",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusDeployed, simpleManifest)
				c.release("app", "prod", 2, common.StatusFailed, simpleManifest)
				stripStatusLabel(t, c, "prod", "app", 1)
			},
			problems: false,
			want:     nil,
		},
		{
			name: "failed latest without status label next to a deployed revision",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusDeployed, simpleManifest)
				c.release("app", "prod", 2, common.StatusFailed, simpleManifest)
				stripStatusLabel(t, c, "prod", "app", 2)
			},
			problems: false,
			want:     nil,
		},
		{
			name: "failed revisions without status labels are reported",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusFailed, simpleManifest)
				c.release("app", "prod", 2, common.StatusFailed, simpleManifest)
				stripStatusLabel(t, c, "prod", "app", 1)
				stripStatusLabel(t, c, "prod", "app", 2)
			},
			problems: true,
			want:     []stuckRow{{"app", "prod", 2, "no-deployed-revision", hoursOld(2), "helm uninstall app -n prod"}},
		},
		{
			name: "superseded revision without status label is used for the rollback",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusSuperseded, simpleManifest)
				c.release("app", "prod", 2, common.StatusFailed, simpleManifest)
				stripStatusLabel(t, c, "prod", "app", 1)
			},
			problems: true,
			want:     []stuckRow{{"app", "prod", 2, "no-deployed-revision", hoursOld(2), "helm rollback app 1 -n prod"}},
		},
		{
			name: "releases are grouped by namespace and name",
			setup: func(_ *testing.T, c *cluster) {
				c.release("app", "prod", 1, common.StatusDeployed, simpleManifest)
				c.release("app", "dev", 1, common.StatusFailed, simpleManifest)
			},
			args:     []string{"-A"},
			problems: true,
			want:     []stuckRow{{"app", "dev", 1, "no-deployed-revision", hoursOld(1), "helm uninstall app -n dev"}},
		},
		{
			name: "mixed states are sorted by namespace and release",
			setup: func(_ *testing.T, c *cluster) {
				c.release("c", "prod", 1, common.StatusFailed, simpleManifest)
				writeRecord(t, c, "prod", stuckRecord("b", "prod", 1, common.StatusUninstalling, ago(9*time.Hour), ago(time.Hour)))
				c.release("a", "prod", 1, common.StatusPendingUpgrade, simpleManifest)
				c.release("z", "dev", 1, common.StatusFailed, simpleManifest)
				c.release("ok", "prod", 1, common.StatusDeployed, simpleManifest)
			},
			args:     []string{"-A"},
			problems: true,
			want: []stuckRow{
				{"z", "dev", 1, "no-deployed-revision", hoursOld(1), "helm uninstall z -n dev"},
				{"a", "prod", 1, "pending-upgrade", hoursOld(1), "helm uninstall a -n prod"},
				{"b", "prod", 1, "uninstalling", ago(time.Hour), "helm uninstall b -n prod"},
				{"c", "prod", 1, "no-deployed-revision", hoursOld(1), "helm uninstall c -n prod"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			tt.setup(t, c)
			ns := tt.ns
			if ns == "" {
				ns = "prod"
			}
			out, err := run(t, c, ns, append([]string{"stuck", "-o", "json"}, tt.args...)...)
			wantProblems(t, err, tt.problems)
			res := decodeStuck(t, out)
			if res.DecodeErrors != 0 {
				t.Errorf("decodeErrors = %d", res.DecodeErrors)
			}
			if len(res.Releases) != len(tt.want) {
				t.Fatalf("got %d rows, want %d:\n%s", len(res.Releases), len(tt.want), out)
			}
			for i, w := range tt.want {
				g := res.Releases[i]
				if g.Release != w.Release || g.Namespace != w.Namespace || g.Revision != w.Revision ||
					g.Status != w.Status || g.Fix != w.Fix || !g.Updated.Equal(w.Updated) {
					t.Errorf("row %d:\n got %+v\nwant %+v", i, g, w)
				}
			}
		})
	}
}

func TestStuckKeptHistoryConfigMapStorage(t *testing.T) {
	t.Parallel()
	cl := configMapClients(t, "prod",
		stuckRecord("app", "prod", 1, common.StatusUninstalled, ago(9*time.Hour), ago(time.Hour)),
		stuckRecord("web", "prod", 1, common.StatusSuperseded, ago(9*time.Hour), time.Time{}),
		stuckRecord("web", "prod", 2, common.StatusDeployed, ago(8*time.Hour), time.Time{}),
	)
	out, err := runWithClients(t, cl, "stuck", "-o", "json")
	wantProblems(t, err, true)
	res := decodeStuck(t, out)
	want := stuckRow{"app", "prod", 1, "no-deployed-revision", ago(9 * time.Hour), "kubectl delete configmap -n prod -l owner=helm,name=app"}
	if len(res.Releases) != 1 || res.Releases[0].Fix != want.Fix || res.Releases[0].Status != want.Status || res.Releases[0].Release != want.Release {
		t.Fatalf("want %+v, got:\n%s", want, out)
	}
}

func TestStuckJSONShapeWithNewStates(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.release("failed", "prod", 1, common.StatusFailed, simpleManifest)
	writeRecord(t, c, "prod", stuckRecord("leaving", "prod", 1, common.StatusUninstalling, ago(9*time.Hour), ago(time.Hour)))
	out, err := run(t, c, "prod", "stuck", "-o", "json")
	wantProblems(t, err, true)
	var raw struct {
		Releases []map[string]any `json:"releases"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.Releases) != 2 {
		t.Fatalf("want 2 rows:\n%s", out)
	}
	wantKeys := []string{"fix", "namespace", "release", "revision", "status", "updated"}
	var statuses []string
	for _, r := range raw.Releases {
		var keys []string
		for k := range r {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, wantKeys) {
			t.Errorf("row keys = %v, want %v", keys, wantKeys)
		}
		s, _ := r["status"].(string)
		statuses = append(statuses, s)
	}
	if !slices.Equal(statuses, []string{"no-deployed-revision", "uninstalling"}) {
		t.Errorf("statuses = %v", statuses)
	}
}

func TestStuckShortHelp(t *testing.T) {
	t.Parallel()
	if got, want := newStuckCommand(NewOptions()).Short, "Find releases stuck pending, uninstalling or with no deployed revision"; got != want {
		t.Fatalf("Short = %q, want %q", got, want)
	}
}

func TestNoDeployedFix(t *testing.T) {
	t.Parallel()
	rel := func(version int, status common.Status) *rspb.Release {
		return &rspb.Release{Name: "app", Namespace: "prod", Version: version, Info: &rspb.Info{Status: status}}
	}
	tests := []struct {
		name      string
		rels      []*rspb.Release
		driver    string
		storageNs string
		want      string
	}{
		{"all failed", []*rspb.Release{rel(1, common.StatusFailed), rel(2, common.StatusFailed)}, helm.StorageSecret, "prod", "helm uninstall app -n prod"},
		{"highest superseded in unsorted history", []*rspb.Release{rel(3, common.StatusFailed), rel(1, common.StatusSuperseded), rel(2, common.StatusSuperseded)}, helm.StorageSecret, "prod", "helm rollback app 2 -n prod"},
		{"superseded wins over kept history", []*rspb.Release{rel(2, common.StatusUninstalled), rel(1, common.StatusSuperseded)}, helm.StorageSecret, "prod", "helm rollback app 1 -n prod"},
		{"kept history in secrets", []*rspb.Release{rel(1, common.StatusUninstalled)}, helm.StorageSecret, "prod", "kubectl delete secret -n prod -l owner=helm,name=app"},
		{"kept history in configmaps", []*rspb.Release{rel(1, common.StatusUninstalled)}, helm.StorageConfigMap, "prod", "kubectl delete configmap -n prod -l owner=helm,name=app"},
		{"kept history stored in another namespace", []*rspb.Release{rel(1, common.StatusUninstalled)}, helm.StorageSecret, "helm-store", "kubectl delete secret -n helm-store -l owner=helm,name=app"},
		{"only the latest revision counts as kept history", []*rspb.Release{rel(1, common.StatusUninstalled), rel(2, common.StatusFailed)}, helm.StorageSecret, "prod", "helm uninstall app -n prod"},
		{"helm commands use the release namespace", []*rspb.Release{rel(1, common.StatusFailed)}, helm.StorageSecret, "helm-store", "helm uninstall app -n prod"},
		{"rollback uses the release namespace", []*rspb.Release{rel(1, common.StatusSuperseded), rel(2, common.StatusFailed)}, helm.StorageSecret, "helm-store", "helm rollback app 1 -n prod"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := noDeployedFix(tt.rels, tt.driver, tt.storageNs); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
