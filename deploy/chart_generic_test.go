package deploy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDefaultsAreGeneric: the default render needs nothing beyond CNPG — no
// secrets-manager resources, no Ingress, no Prometheus Operator objects, no
// backup store — and names every external dependency after the release.
func TestDefaultsAreGeneric(t *testing.T) {
	docs := render(t)
	for k := range docs {
		kind := strings.SplitN(k, "/", 2)[0]
		assert.NotContains(t, []string{"Secret", "OnePasswordItem", "Ingress", "PodMonitor", "ObjectStore", "ScheduledBackup"}, kind,
			"%s must not render by default", k)
	}

	cluster := docs["Cluster/earmark-pg"]
	require.NotNil(t, cluster, "CNPG Cluster not rendered; have %v", keys(docs))
	assert.Nil(t, dig(t, cluster, "spec", "storage", "storageClass"), "empty storageClass must be omitted")
	assert.Nil(t, dig(t, cluster, "spec", "plugins"), "no backup plugin unless cnpg.backup.enabled")
	assert.Equal(t, false, dig(t, cluster, "spec", "monitoring", "enablePodMonitor"))
	assert.Equal(t, true, dig(t, cluster, "spec", "enablePDB"))
	assert.Equal(t, "earmark-pg-credentials", dig(t, cluster, "spec", "bootstrap", "initdb", "secret", "name"))

	for name, spec := range podSpecs(t, docs) {
		assert.Nil(t, dig(t, spec, "securityContext"), "%s: no pod securityContext by default", name)
		c := dig(t, spec, "containers", 0)
		assert.Equal(t, 65532, dig(t, c, "securityContext", "runAsUser"), name)
		assert.Nil(t, dig(t, c, "envFrom"), name)
		db := hasNamed(t, dig(t, c, "env"), "DATABASE_URL")
		require.NotNil(t, db, name)
		assert.Equal(t, "earmark-pg-credentials", dig(t, db, "valueFrom", "secretKeyRef", "name"), name)
	}
	books := hasNamed(t, dig(t, docs["Deployment/earmark-ingest"], "spec", "template", "spec", "volumes"), "books")
	require.NotNil(t, books)
	assert.Equal(t, "earmark-books", dig(t, books, "persistentVolumeClaim", "claimName"))
}

// TestNamesFollowRelease: derived names track the release, not a fixed string.
func TestNamesFollowRelease(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH")
	}
	out, err := exec.Command("helm", "template", "kb", chartDir,
		"--set", "cnpg.backup.enabled=true", "--set", "cnpg.backup.s3Endpoint=https://s3.example.com").CombinedOutput()
	require.NoError(t, err, "%s", out)
	for _, want := range []string{
		"name: kb-pg\n",
		"name: kb-backup-store\n",
		"barmanObjectName: kb-backup-store",
		`name: "kb-pg-credentials"`,
		`name: "kb-s3-backup"`,
		`claimName: "kb-books"`,
	} {
		assert.Contains(t, string(out), want)
	}
}

func TestIngress(t *testing.T) {
	docs := render(t, "ingress.enabled=true", "ingress.host=earmark.example.com")
	ing := docs["Ingress/earmark"]
	require.NotNil(t, ing)
	assert.Nil(t, dig(t, ing, "spec", "tls"), "TLS only when tlsSecretName is set")
	assert.Nil(t, dig(t, ing, "spec", "ingressClassName"))
	assert.Nil(t, dig(t, ing, "metadata", "annotations"))
	assert.Equal(t, "earmark.example.com", dig(t, ing, "spec", "rules", 0, "host"))

	docs = render(t, "ingress.enabled=true", "ingress.host=earmark.example.com",
		"ingress.className=nginx", "ingress.tlsSecretName=earmark-tls")
	ing = docs["Ingress/earmark"]
	assert.Equal(t, "nginx", dig(t, ing, "spec", "ingressClassName"))
	assert.Equal(t, "earmark-tls", dig(t, ing, "spec", "tls", 0, "secretName"))
	assert.Equal(t, "earmark.example.com", dig(t, ing, "spec", "tls", 0, "hosts", 0))
}

func TestIngressRequiresHost(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH")
	}
	out, err := exec.Command("helm", "template", "earmark", chartDir, "--set", "ingress.enabled=true").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "ingress.host is required")
}

func TestCNPGBackup(t *testing.T) {
	docs := render(t,
		"cnpg.backup.enabled=true",
		"cnpg.backup.s3Endpoint=https://s3.example.com",
		"cnpg.backup.existingSecret=shared-s3",
		"cnpg.storage.storageClass=fast",
		"cnpg.enablePDB=false",
		"cnpg.monitoring.enablePodMonitor=true",
	)
	store := docs["ObjectStore/earmark-backup-store"]
	require.NotNil(t, store, "ObjectStore not rendered; have %v", keys(docs))
	assert.Equal(t, "https://s3.example.com", dig(t, store, "spec", "configuration", "endpointURL"))
	creds := dig(t, store, "spec", "configuration", "s3Credentials")
	assert.Equal(t, map[string]any{"name": "shared-s3", "key": "ACCESS_KEY_ID"}, dig(t, creds, "accessKeyId"))
	assert.Equal(t, map[string]any{"name": "shared-s3", "key": "ACCESS_SECRET_KEY"}, dig(t, creds, "secretAccessKey"))
	assert.Equal(t, map[string]any{"name": "shared-s3", "key": "REGION"}, dig(t, creds, "region"))

	cluster := docs["Cluster/earmark-pg"]
	assert.Equal(t, "earmark-backup-store", dig(t, cluster, "spec", "plugins", 0, "parameters", "barmanObjectName"))
	assert.Equal(t, "fast", dig(t, cluster, "spec", "storage", "storageClass"))
	assert.Equal(t, false, dig(t, cluster, "spec", "enablePDB"))
	assert.Equal(t, true, dig(t, cluster, "spec", "monitoring", "enablePodMonitor"))
	assert.NotNil(t, docs["ScheduledBackup/earmark-pg-backup"])
}

func TestCNPGBackupRequiresEndpoint(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH")
	}
	out, err := exec.Command("helm", "template", "earmark", chartDir, "--set", "cnpg.backup.enabled=true").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "cnpg.backup.s3Endpoint is required")
}

// TestExtraObjects: map and string entries both render, through tpl.
func TestExtraObjects(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH")
	}
	values := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(values, []byte(`extraObjects:
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: "{{ .Release.Name }}-extra"
  - |
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: {{ include "earmark.fullname" . }}-extra-string
`), 0o600))
	out, err := exec.Command("helm", "template", "earmark", chartDir, "-f", values).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "name: 'earmark-extra'\n")
	assert.Contains(t, string(out), "name: earmark-extra-string\n")
}

// TestPodSettingsReachEveryWorkload: podSecurityContext, securityContext and
// envFrom apply to both Deployments and both CronJobs.
func TestPodSettingsReachEveryWorkload(t *testing.T) {
	docs := render(t,
		"evalBackfill.enabled=true", "batch.enabled=true",
		"podSecurityContext.fsGroup=2000",
		"securityContext.runAsUser=1234",
		"envFrom[0].configMapRef.name=otel",
		"secrets.absToken.existingSecret=abs", "config.absURL=http://abs.example.com",
		"secrets.aiApiKey.existingSecret=gw",
	)
	specs := podSpecs(t, docs)
	require.Len(t, specs, 4)
	for name, spec := range specs {
		assert.Equal(t, 2000, dig(t, spec, "securityContext", "fsGroup"), name)
		c := dig(t, spec, "containers", 0)
		assert.Equal(t, 1234, dig(t, c, "securityContext", "runAsUser"), name)
		assert.Equal(t, "otel", dig(t, c, "envFrom", 0, "configMapRef", "name"), name)
		abs := hasNamed(t, dig(t, c, "env"), "ABS_TOKEN")
		require.NotNil(t, abs, name)
		assert.Equal(t, map[string]any{"name": "abs", "key": "api_token"}, dig(t, abs, "valueFrom", "secretKeyRef"), name)
		gw := hasNamed(t, dig(t, c, "env"), "LITELLM_API_KEY")
		require.NotNil(t, gw, name)
		assert.Equal(t, map[string]any{"name": "gw", "key": "API_KEY"}, dig(t, gw, "valueFrom", "secretKeyRef"), name)
	}
}

func TestAbsURLRequiresTokenSecret(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH")
	}
	out, err := exec.Command("helm", "template", "earmark", chartDir, "--set", "config.absURL=http://abs.example.com").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "secrets.absToken.existingSecret is empty")
}

func TestMCPResourcesOverride(t *testing.T) {
	docs := render(t, "mcp.resources.requests.memory=128Mi")
	mcp := dig(t, docs["Deployment/earmark-mcp"], "spec", "template", "spec", "containers", 0, "resources")
	assert.Equal(t, map[string]any{"requests": map[string]any{"memory": "128Mi"}}, mcp)
	ingest := dig(t, docs["Deployment/earmark-ingest"], "spec", "template", "spec", "containers", 0, "resources")
	assert.Equal(t, "2Gi", dig(t, ingest, "limits", "memory"), "ingest keeps the shared resources")
}

func TestCronJobPriorityClass(t *testing.T) {
	docs := render(t, "evalBackfill.enabled=true", "batch.enabled=true")
	for _, n := range []string{"CronJob/earmark-eval-backfill", "CronJob/earmark-batch"} {
		assert.Nil(t, dig(t, cronPodSpec(t, docs[n]), "priorityClassName"), n)
	}
	docs = render(t, "evalBackfill.enabled=true", "batch.enabled=true",
		"evalBackfill.priorityClassName=low", "batch.priorityClassName=lower")
	assert.Equal(t, "low", dig(t, cronPodSpec(t, docs["CronJob/earmark-eval-backfill"]), "priorityClassName"))
	assert.Equal(t, "lower", dig(t, cronPodSpec(t, docs["CronJob/earmark-batch"]), "priorityClassName"))
}

// TestPodMonitorSkipsCNPGPods: the chart's CNPG pods share the selector labels,
// so the PodMonitor must exclude them (CNPG has its own PodMonitor).
func TestPodMonitorSkipsCNPGPods(t *testing.T) {
	docs := render(t, "podMonitor.enabled=true")
	pm := docs["PodMonitor/earmark"]
	require.NotNil(t, pm)
	assert.Equal(t, []any{map[string]any{"key": "cnpg.io/cluster", "operator": "DoesNotExist"}},
		dig(t, pm, "spec", "selector", "matchExpressions"))
}
