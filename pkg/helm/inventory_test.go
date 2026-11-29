// Copyright 2026 Nudgebee, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package helm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/release"
	helmdriver "helm.sh/helm/v3/pkg/storage/driver"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const sentinel = "SENTINEL-SECRET-VALUE-9f2c"

const manifest = `---
apiVersion: v1
kind: Secret
metadata:
  name: app-creds
stringData:
  password: ` + sentinel + `
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
spec:
  template:
    spec:
      initContainers:
        - name: init
          image: docker.io/library/busybox:1.36
      containers:
        - name: app
          image: ghcr.io/example/app:2.1.0
          env:
            - name: TOKEN
              value: ` + sentinel + `
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: backup
spec:
  jobTemplate:
    spec:
      template:
        spec:
          containers:
            - name: backup
              image: ghcr.io/example/backup:1.0.0
`

func storeRelease(t *testing.T, client *fake.Clientset, r *release.Release) {
	t.Helper()
	require.NoError(t, helmdriver.NewSecrets(client.CoreV1().Secrets(r.Namespace)).Create(
		r.Name+".v"+string(rune('0'+r.Version)), r))
}

func appRelease(version int, status release.Status) *release.Release {
	return &release.Release{
		Name:      "app",
		Namespace: "prod",
		Version:   version,
		Info:      &release.Info{Status: status},
		Config:    map[string]any{"auth": map[string]any{"password": sentinel}},
		Manifest:  manifest,
		Chart: &chart.Chart{
			Metadata: &chart.Metadata{
				Name:        "app",
				Version:     "2.1.0",
				AppVersion:  "2.1",
				KubeVersion: ">=1.25.0-0",
				Home:        "https://user:" + sentinel + "@charts.example.com/app?token=" + sentinel,
				Sources:     []string{"https://github.com/example/app#readme", "https://github.com/example/app-chart"},
				Deprecated:  false,
				Annotations: map[string]string{
					"artifacthub.io/images":           "- image: ghcr.io/example/app:2.1.0",
					"org.opencontainers.image.source": "https://github.com/example/app",
					"internal/owner":                  sentinel,
					"artifacthub.io/changes":          "- fixed " + sentinel,
					"artifacthub.io/links":            "- url: https://u:" + sentinel + "@docs.example.com",
				},
				Dependencies: []*chart.Dependency{
					{Name: "redis", Version: "17.x", Repository: "oci://registry-1.docker.io/bitnamicharts"},
					{Name: "lib", Version: "1.0.0", Repository: "https://ci:" + sentinel + "@charts.example.com/private?key=" + sentinel},
					{Name: "local", Repository: "file://../local"},
				},
			},
			// Templates and files must never be read into the inventory.
			Templates: nil,
		},
	}
}

func TestCollectInventory_SecretsModeKeepsLatestRevisionAndNoSecrets(t *testing.T) {
	client := fake.NewClientset()
	storeRelease(t, client, appRelease(1, release.StatusDeployed))
	storeRelease(t, client, appRelease(2, release.StatusFailed))

	inv, err := CollectInventory(context.Background(), client, "")
	require.NoError(t, err)
	assert.Equal(t, ReleaseSourceSecrets, inv.Mode)
	assert.True(t, inv.SecretsReadable)
	require.Len(t, inv.Releases, 1)

	r := inv.Releases[0]
	assert.Equal(t, 2, r.Revision, "the latest revision wins")
	assert.Equal(t, "failed", r.Status, "a failed latest revision is kept, not dropped")
	require.NotNil(t, r.Chart)
	assert.Equal(t, "2.1.0", r.Chart.Version)
	assert.Equal(t, ">=1.25.0-0", r.Chart.KubeVersion)
	assert.Equal(t, "https://charts.example.com/app", r.Chart.Home)
	assert.Equal(t, []string{"https://github.com/example/app", "https://github.com/example/app-chart"}, r.Chart.Sources)
	assert.Equal(t, map[string]string{
		"artifacthub.io/images":           "- image: ghcr.io/example/app:2.1.0",
		"org.opencontainers.image.source": "https://github.com/example/app",
	}, r.Chart.Annotations)
	assert.Equal(t, []InventoryDependency{
		{Name: "redis", Version: "17.x", Repository: "oci://registry-1.docker.io/bitnamicharts"},
		{Name: "lib", Version: "1.0.0", Repository: "https://charts.example.com/private"},
		{Name: "local", Repository: "file://../local"},
	}, r.Dependencies)
	assert.Equal(t, []string{"docker.io/library/busybox:1.36", "ghcr.io/example/app:2.1.0", "ghcr.io/example/backup:1.0.0"}, r.Images)

	out, err := json.Marshal(inv)
	require.NoError(t, err)
	assert.NotContains(t, string(out), sentinel, "values, manifest, Secret data, credentials and other annotations must not leave the cluster")
}

func TestCollectInventory_ForbiddenSecretsFallsBackToLabels(t *testing.T) {
	single := helmMeta("redis", "data", "redis", "redis-17.11.8")
	single.Labels[appVersionLabel] = "7.0.12"
	single.Labels[instanceLabel] = "redis"
	umbrellaA := helmMeta("api", "platform", "platform", "api-1.2.0")
	umbrellaB := helmMeta("worker", "platform", "platform", "worker-1.2.0")

	client := fake.NewClientset(
		&appsv1.StatefulSet{ObjectMeta: single, Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "redis", Image: "docker.io/bitnami/redis:7.0.12"}},
		}}}},
		&appsv1.Deployment{ObjectMeta: umbrellaA, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "api", Image: "ghcr.io/example/api:1.2.0"}},
		}}}},
		&batchv1.CronJob{ObjectMeta: umbrellaB, Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker", Image: "ghcr.io/example/worker:1.2.0"}},
		}}}}}},
	)
	client.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
	})

	inv, err := CollectInventory(context.Background(), client, "")
	require.NoError(t, err)
	assert.Equal(t, ReleaseSourceLabels, inv.Mode)
	assert.False(t, inv.SecretsReadable)
	require.Len(t, inv.Releases, 2)

	// Sorted by namespace: data (redis) before platform.
	umbrella := inv.Releases[1]
	assert.Equal(t, "platform", umbrella.Release)
	assert.Nil(t, umbrella.Chart, "the parent of an umbrella release is not guessed")
	assert.Equal(t, []string{"api-1.2.0", "worker-1.2.0"}, umbrella.ChartsSeen)
	assert.Equal(t, []string{"ghcr.io/example/api:1.2.0", "ghcr.io/example/worker:1.2.0"}, umbrella.Images)

	redis := inv.Releases[0]
	require.NotNil(t, redis.Chart)
	assert.Equal(t, "redis", redis.Chart.Name)
	assert.Equal(t, "17.11.8", redis.Chart.Version)
	assert.Equal(t, "7.0.12", redis.AppVersionLabel)
	assert.Equal(t, "redis", redis.InstanceLabel)
	assert.Equal(t, "unknown", redis.Status)
	assert.Equal(t, []string{"docker.io/bitnami/redis:7.0.12"}, redis.Images)
}

func TestCollectInventory_OtherSecretsErrorIsNotHiddenByLabels(t *testing.T) {
	client := fake.NewClientset(&appsv1.Deployment{ObjectMeta: helmMeta("api", "app", "api", "api-2.0.0")})
	client.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("etcd is down")
	})
	_, err := CollectInventory(context.Background(), client, "")
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "listing release secrets"))
}

func TestCollectInventory_LabelsModeWithNothingListableFails(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{}, "", nil)
	})
	_, err := CollectInventory(context.Background(), client, "")
	require.Error(t, err)
	assert.False(t, errors.Is(err, context.Canceled))
}

func TestCleanURL(t *testing.T) {
	cases := map[string]string{
		"":                                         "",
		"https://charts.example.com":               "https://charts.example.com",
		"https://u:p@charts.example.com/x?t=1#f":   "https://charts.example.com/x",
		"oci://registry.example.com/charts":        "oci://registry.example.com/charts",
		"oci://u:p@registry.example.com/charts?x":  "oci://registry.example.com/charts",
		"file://../sub":                            "file://../sub",
		"@stable":                                  "@stable",
		"alias:stable?x=1":                         "alias:stable",
		"user:pass@host/x":                         "host/x",
		"user:pass@host":                           "host",
		"https://user:pa#ss@host/x":                "https://host/x",
		"https://user:pa?ss@host/x?y=1":            "https://host/x",
		"https://token@github.com/org/repo#readme": "https://github.com/org/repo",
	}
	for in, want := range cases {
		assert.Equal(t, want, cleanURL(in), in)
	}
}

func TestCappedListsReportTheirTotal(t *testing.T) {
	items := make([]string, maxInventoryImages+5)
	for i := range items {
		items[i] = string(rune('a' + i%26))
	}
	got, total := capped(items, maxInventoryImages)
	assert.Len(t, got, maxInventoryImages)
	assert.Equal(t, maxInventoryImages+5, total)
	got, total = capped(items[:3], maxInventoryImages)
	assert.Len(t, got, 3)
	assert.Zero(t, total)
}

func TestCollectInventory_LabelsModeSeesJobOnlyReleases(t *testing.T) {
	client := fake.NewClientset(&batchv1.Job{ObjectMeta: helmMeta("migrate", "app", "migrations", "migrations-0.1.0"), Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "m", Image: "ghcr.io/example/migrations:0.1.0"}},
	}}}})
	client.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
	})
	inv, err := CollectInventory(context.Background(), client, "")
	require.NoError(t, err)
	require.Len(t, inv.Releases, 1)
	assert.Equal(t, "migrations", inv.Releases[0].Release)
	assert.Equal(t, []string{"ghcr.io/example/migrations:0.1.0"}, inv.Releases[0].Images)
}

func TestImagesFromManifestReadsPodSpecsOnly(t *testing.T) {
	m := `---
apiVersion: v1
kind: Pod
spec:
  containers:
    - image: example/pod:1
---
apiVersion: v1
kind: List
items:
  - apiVersion: apps/v1
    kind: ReplicaSet
    spec:
      template:
        spec:
          containers:
            - image: example/rs:1
---
apiVersion: example.com/v1
kind: Foo
spec:
  containers:
    - image: not-a-pod
  nested:
    containers:
      - image: also-not-a-pod
---
apiVersion: v1
kind: ConfigMap
data:
  conf: |
    containers:
      - image: in-a-string
`
	assert.Equal(t, []string{"example/pod:1", "example/rs:1"}, imagesFromManifest(m))
}

func TestCollectInventory_UndecodableSecretIsAWarning(t *testing.T) {
	client := fake.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sh.helm.release.v1.broken.v3", Namespace: "x", Labels: map[string]string{"owner": "helm", "name": "broken", "version": "3"}},
		Data:       map[string][]byte{"release": []byte("not-base64!")},
	})
	storeRelease(t, client, appRelease(1, release.StatusDeployed))
	inv, err := CollectInventory(context.Background(), client, "")
	require.NoError(t, err)
	require.Len(t, inv.Releases, 1)
	assert.Equal(t, "app", inv.Releases[0].Release)
	assert.Equal(t, []string{"release x/broken revision 3: cannot decode its Secret"}, inv.Warnings)
}
