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
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"helm.sh/helm/v3/pkg/chart"
	helmtime "helm.sh/helm/v3/pkg/time"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

// Caps keep one release's entry small however large the chart is. Each capped
// list reports how many items it had before the cap.
const (
	maxInventoryImages      = 50
	maxInventorySources     = 10
	maxInventoryDeps        = 50
	maxInventoryChartsSeen  = 20
	maxInventoryAnnotations = 20

	instanceLabel = "app.kubernetes.io/instance"
)

// Inventory is what helm-inventory prints: the Helm releases installed in the
// cluster, described by metadata only. It never carries release values, the
// rendered manifest, chart templates or files, or any Secret data.
type Inventory struct {
	// Mode is "secrets" when the releases were read from Helm's release
	// Secrets, "labels" when they were derived from object labels.
	Mode            string             `json:"mode"`
	SecretsReadable bool               `json:"secrets_readable"`
	Releases        []InventoryRelease `json:"releases"`
	// Warnings are listing problems that did not stop the run (for example a
	// kind the service account may not list in labels mode).
	Warnings []string `json:"warnings,omitempty"`
}

// InventoryRelease is one installed release.
type InventoryRelease struct {
	Release    string    `json:"release"`
	Namespace  string    `json:"namespace"`
	Status     string    `json:"status"`
	Revision   int       `json:"revision,omitempty"`
	DeployedAt time.Time `json:"deployed_at,omitzero"`

	// Chart is set when the chart is known: always in secrets mode, and in
	// labels mode only when the release's objects carry exactly one chart
	// label (otherwise ChartsSeen lists them and the parent is not guessed).
	Chart *InventoryChart `json:"chart,omitempty"`

	Dependencies      []InventoryDependency `json:"dependencies,omitempty"`
	DependenciesTotal int                   `json:"dependencies_total,omitempty"`

	ChartsSeen      []string `json:"charts_seen,omitempty"`
	ChartsSeenTotal int      `json:"charts_seen_total,omitempty"`
	Images          []string `json:"images,omitempty"`
	ImagesTotal     int      `json:"images_total,omitempty"`
	AppVersionLabel string   `json:"app_version_label,omitempty"`
	InstanceLabel   string   `json:"instance_label,omitempty"`
}

// InventoryChart is the chart's own metadata (Chart.yaml), as recorded in the
// release.
type InventoryChart struct {
	Name         string            `json:"name"`
	Version      string            `json:"version"`
	AppVersion   string            `json:"app_version,omitempty"`
	KubeVersion  string            `json:"kube_version,omitempty"`
	Home         string            `json:"home,omitempty"`
	Sources      []string          `json:"sources,omitempty"`
	SourcesTotal int               `json:"sources_total,omitempty"`
	Deprecated   bool              `json:"deprecated,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
}

// InventoryDependency is one entry of the chart's dependencies.
type InventoryDependency struct {
	Name       string `json:"name"`
	Version    string `json:"version,omitempty"`
	Repository string `json:"repository,omitempty"`
}

// CollectInventory lists the installed Helm releases. It reads Helm's release
// Secrets when the caller may list them, and falls back to object labels only
// when that listing is forbidden; any other error is returned, so a partial
// labels view never stands in for a failed Secrets read.
func CollectInventory(ctx context.Context, client kubernetes.Interface, namespace string) (*Inventory, error) {
	rels, warnings, err := latestReleaseSecrets(ctx, client, namespace)
	switch {
	case err == nil:
		return &Inventory{Mode: ReleaseSourceSecrets, SecretsReadable: true, Releases: fromSecrets(rels), Warnings: warnings}, nil
	case apierrors.IsForbidden(err):
		klog.V(2).Infof("release Secrets are not readable, using labels: %v", err)
	default:
		return nil, fmt.Errorf("listing release secrets: %w", err)
	}
	inv, err := inventoryFromLabels(ctx, client, namespace)
	if err != nil {
		return nil, err
	}
	inv.Mode, inv.SecretsReadable = ReleaseSourceLabels, false
	return inv, nil
}

// slimRelease is the part of a stored Helm release the inventory reads. The
// release's values ("config") and the chart's templates and files are not
// decoded at all.
type slimRelease struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Version   int    `json:"version"`
	Info      *struct {
		Status       string        `json:"status"`
		LastDeployed helmtime.Time `json:"last_deployed"` // Helm writes an unset time as ""
	} `json:"info"`
	Chart *struct {
		Metadata *chart.Metadata `json:"metadata"`
	} `json:"chart"`
	// Manifest is read in the cluster for image references only; it is never
	// part of the output.
	Manifest string `json:"manifest"`
}

// latestReleaseSecrets lists Helm's release Secrets a page at a time and
// decodes only the newest revision of each release, so memory stays bounded
// by one page plus one release per name however long the history is.
func latestReleaseSecrets(ctx context.Context, client kubernetes.Interface, namespace string) ([]slimRelease, []string, error) {
	type best struct {
		revision int
		secret   string
		data     []byte
	}
	latest := map[releaseKey]best{}
	opts := metav1.ListOptions{LabelSelector: "owner=helm", Limit: labelListPageSize}
	for {
		page, err := client.CoreV1().Secrets(namespace).List(ctx, opts)
		if err != nil {
			return nil, nil, err
		}
		for i := range page.Items {
			sec := &page.Items[i]
			name := sec.Labels["name"]
			rev, err := strconv.Atoi(sec.Labels["version"])
			if name == "" || err != nil {
				continue
			}
			k := releaseKey{namespace: sec.Namespace, name: name}
			if cur, ok := latest[k]; !ok || rev > cur.revision {
				latest[k] = best{revision: rev, secret: sec.Name, data: sec.Data["release"]}
			}
		}
		if page.Continue == "" {
			break
		}
		opts.Continue = page.Continue
	}

	var out []slimRelease
	var warnings []string
	for k, b := range latest {
		r, err := decodeSlimRelease(b.data)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("release %s/%s revision %d: cannot decode its Secret", k.namespace, k.name, b.revision))
			continue
		}
		if r.Namespace == "" {
			r.Namespace = k.namespace
		}
		out = append(out, *r)
	}
	sort.Strings(warnings)
	return out, warnings, nil
}

var gzipMagic = []byte{0x1f, 0x8b, 0x08}

// decodeSlimRelease reads Helm's storage format (base64, then gzip, then JSON;
// older releases are not compressed) into a slimRelease.
func decodeSlimRelease(data []byte) (*slimRelease, error) {
	raw, err := base64.StdEncoding.DecodeString(string(data))
	if err != nil {
		return nil, err
	}
	if len(raw) > 3 && bytes.Equal(raw[:3], gzipMagic) {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		defer func() { _ = zr.Close() }()
		if raw, err = io.ReadAll(zr); err != nil {
			return nil, err
		}
	}
	var r slimRelease
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func fromSecrets(rels []slimRelease) []InventoryRelease {
	out := make([]InventoryRelease, 0, len(rels))
	for _, r := range rels {
		ir := InventoryRelease{Release: r.Name, Namespace: r.Namespace, Revision: r.Version}
		if r.Info != nil {
			ir.Status = r.Info.Status
			ir.DeployedAt = r.Info.LastDeployed.Time.UTC()
		}
		if r.Chart != nil && r.Chart.Metadata != nil {
			m := r.Chart.Metadata
			ir.Chart = &InventoryChart{
				Name:        m.Name,
				Version:     m.Version,
				AppVersion:  m.AppVersion,
				KubeVersion: m.KubeVersion,
				Home:        cleanURL(m.Home),
				Deprecated:  m.Deprecated,
				Annotations: keptAnnotations(m.Annotations),
			}
			for _, src := range m.Sources {
				if c := cleanURL(src); c != "" {
					ir.Chart.Sources = append(ir.Chart.Sources, c)
				}
			}
			ir.Chart.Sources, ir.Chart.SourcesTotal = capped(ir.Chart.Sources, maxInventorySources)
			for _, d := range m.Dependencies {
				if d == nil {
					continue
				}
				ir.Dependencies = append(ir.Dependencies, InventoryDependency{Name: d.Name, Version: d.Version, Repository: cleanURL(d.Repository)})
			}
			if len(ir.Dependencies) > maxInventoryDeps {
				ir.DependenciesTotal = len(ir.Dependencies)
				ir.Dependencies = ir.Dependencies[:maxInventoryDeps]
			}
		}
		ir.Images, ir.ImagesTotal = capped(imagesFromManifest(r.Manifest), maxInventoryImages)
		out = append(out, ir)
	}
	sortReleases(out)
	return out
}

// keptAnnotations returns the few Chart.yaml annotations a resolver uses:
// the declared images, the security-update and prerelease flags, and the
// source repository (cleaned like any other URL). Free-text annotations such
// as change logs and links are dropped.
func keptAnnotations(in map[string]string) map[string]string {
	out := map[string]string{}
	for _, k := range []string{"artifacthub.io/images", "artifacthub.io/containsSecurityUpdates", "artifacthub.io/prerelease"} {
		if v, ok := in[k]; ok {
			if len(v) > 8192 {
				v = v[:8192]
			}
			out[k] = v
		}
	}
	if v := cleanURL(in["org.opencontainers.image.source"]); v != "" {
		out["org.opencontainers.image.source"] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// cleanURL drops credentials, query and fragment from a URL-like value so a
// chart source or dependency repository never carries a token. It works on
// the text, not url.Parse, so it also cleans values url.Parse rejects (a "#"
// or "?" inside a password) or misreads (schemeless "user:pass@host/x"):
// everything up to the last "@" of the authority is removed first, then
// anything from the first "?" or "#". Helm repository aliases ("@stable",
// "alias:stable") keep their form.
func cleanURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "@") {
		return cutQueryFragment(raw)
	}
	scheme, rest := "", raw
	if i := strings.Index(raw, "://"); i >= 0 {
		scheme, rest = raw[:i+3], raw[i+3:]
	}
	authority, path := rest, ""
	if i := strings.Index(rest, "/"); i >= 0 {
		authority, path = rest[:i], rest[i:]
	}
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	}
	return cutQueryFragment(scheme + authority + path)
}

func cutQueryFragment(s string) string {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		return s[:i]
	}
	return s
}

// imagesFromManifest returns the container images referenced by the pod specs
// in a rendered Helm manifest, deduplicated and sorted.
func imagesFromManifest(manifest string) []string {
	if strings.TrimSpace(manifest) == "" {
		return nil
	}
	set := map[string]bool{}
	dec := yaml.NewYAMLReader(bufio.NewReader(strings.NewReader(manifest)))
	for {
		doc, err := dec.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			klog.V(3).Infof("reading manifest document: %v", err)
			break
		}
		var obj map[string]any
		if err := yaml.Unmarshal(doc, &obj); err != nil || obj == nil {
			continue
		}
		collectImages(obj, set)
	}
	return sortedKeys(set)
}

// collectImages records container images from the pod spec of a workload
// object: a Pod's spec, spec.template.spec (Deployment, StatefulSet,
// DaemonSet, ReplicaSet, Job and look-alikes) or
// spec.jobTemplate.spec.template.spec (CronJob). A "List" is walked item by
// item. Other objects, such as custom resources with their own "containers"
// field, are ignored.
func collectImages(obj map[string]any, set map[string]bool) {
	if items, ok := obj["items"].([]any); ok && strings.HasSuffix(asString(obj["kind"]), "List") {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				collectImages(m, set)
			}
		}
		return
	}
	var spec map[string]any
	if asString(obj["kind"]) == "Pod" {
		spec = path(obj, "spec")
	} else if s := path(obj, "spec", "template", "spec"); s != nil {
		spec = s
	} else {
		spec = path(obj, "spec", "jobTemplate", "spec", "template", "spec")
	}
	if spec == nil {
		return
	}
	for _, key := range []string{"initContainers", "containers", "ephemeralContainers"} {
		list, _ := spec[key].([]any)
		for _, c := range list {
			if cm, ok := c.(map[string]any); ok {
				if img := asString(cm["image"]); img != "" {
					set[img] = true
				}
			}
		}
	}
}

func path(m map[string]any, keys ...string) map[string]any {
	cur := m
	for _, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// inventoryObject is one labelled object as the labels inventory sees it.
type inventoryObject struct {
	Namespace   string
	Labels      map[string]string
	Annotations map[string]string
	Created     time.Time
	HelmUpdated time.Time
	Images      []string
}

// inventoryLister lists one kind, one page at a time, keeping pod-template
// images for workload kinds.
type inventoryLister struct {
	kind string
	list func(ctx context.Context, ns string, o metav1.ListOptions) ([]inventoryObject, string, error)
}

func podImages(spec corev1.PodSpec) []string {
	var out []string
	for _, cs := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for _, c := range cs {
			if c.Image != "" {
				out = append(out, c.Image)
			}
		}
	}
	return out
}

func meta(m metav1.ObjectMeta, images []string) inventoryObject {
	return inventoryObject{Namespace: m.Namespace, Labels: m.Labels, Annotations: m.Annotations, Created: m.CreationTimestamp.Time, HelmUpdated: helmUpdateTime(m), Images: images}
}

func inventoryListers(client kubernetes.Interface) []inventoryLister {
	return []inventoryLister{
		{"deployments", func(ctx context.Context, ns string, o metav1.ListOptions) ([]inventoryObject, string, error) {
			l, err := client.AppsV1().Deployments(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]inventoryObject, len(l.Items))
			for i := range l.Items {
				out[i] = meta(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"statefulsets", func(ctx context.Context, ns string, o metav1.ListOptions) ([]inventoryObject, string, error) {
			l, err := client.AppsV1().StatefulSets(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]inventoryObject, len(l.Items))
			for i := range l.Items {
				out[i] = meta(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"daemonsets", func(ctx context.Context, ns string, o metav1.ListOptions) ([]inventoryObject, string, error) {
			l, err := client.AppsV1().DaemonSets(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]inventoryObject, len(l.Items))
			for i := range l.Items {
				out[i] = meta(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"cronjobs", func(ctx context.Context, ns string, o metav1.ListOptions) ([]inventoryObject, string, error) {
			l, err := client.BatchV1().CronJobs(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]inventoryObject, len(l.Items))
			for i := range l.Items {
				out[i] = meta(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.JobTemplate.Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		// Jobs a release installs directly (for example a migration Job); Jobs
		// a CronJob starts carry the CronJob's labels only when the chart
		// templated them, and are grouped under the same release either way.
		{"jobs", func(ctx context.Context, ns string, o metav1.ListOptions) ([]inventoryObject, string, error) {
			l, err := client.BatchV1().Jobs(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]inventoryObject, len(l.Items))
			for i := range l.Items {
				out[i] = meta(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"services", func(ctx context.Context, ns string, o metav1.ListOptions) ([]inventoryObject, string, error) {
			l, err := client.CoreV1().Services(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]inventoryObject, len(l.Items))
			for i := range l.Items {
				out[i] = meta(l.Items[i].ObjectMeta, nil)
			}
			return out, l.Continue, nil
		}},
		{"configmaps", func(ctx context.Context, ns string, o metav1.ListOptions) ([]inventoryObject, string, error) {
			l, err := client.CoreV1().ConfigMaps(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]inventoryObject, len(l.Items))
			for i := range l.Items {
				out[i] = meta(l.Items[i].ObjectMeta, nil)
			}
			return out, l.Continue, nil
		}},
	}
}

// inventoryFromLabels groups labelled objects (workloads, cronjobs, jobs,
// services and configmaps) by the release that owns them
// (meta.helm.sh/release-name and -namespace). Unlike the labels source of
// `find`, a release whose objects carry several chart labels (an umbrella
// chart) is kept: every label goes into ChartsSeen and Chart is left unset,
// because the parent chart cannot be read from labels.
func inventoryFromLabels(ctx context.Context, client kubernetes.Interface, namespace string) (*Inventory, error) {
	var objects []inventoryObject
	var warnings []string
	listers := inventoryListers(client)
	selectors := []string{chartLabel, legacyChartLabel + ",!" + chartLabel}
	failed := 0
	for _, l := range listers {
		for _, selector := range selectors {
			opts := metav1.ListOptions{LabelSelector: selector, Limit: labelListPageSize}
			for {
				items, cont, err := l.list(ctx, namespace, opts)
				if err != nil {
					failed++
					warnings = append(warnings, fmt.Sprintf("%s: %s", l.kind, apiReason(err)))
					break
				}
				objects = append(objects, items...)
				if cont == "" {
					break
				}
				opts.Continue = cont
			}
		}
	}
	if failed == len(listers)*len(selectors) {
		return nil, fmt.Errorf("could not list any labelled objects: %s", strings.Join(warnings, "; "))
	}
	return &Inventory{Releases: groupInventory(objects), Warnings: dedupe(warnings)}, nil
}

// apiReason is a short reason for a listing error without the server's full
// message.
func apiReason(err error) string {
	if r := apierrors.ReasonForError(err); r != metav1.StatusReasonUnknown {
		return string(r)
	}
	return "error"
}

type inventoryGroup struct {
	charts, appVersions, instances, images map[string]bool
	firstCreated, lastHelmUpdate           time.Time
}

func groupInventory(objects []inventoryObject) []InventoryRelease {
	groups := map[releaseKey]*inventoryGroup{}
	for _, o := range objects {
		name := o.Annotations[releaseNameAnnotation]
		chartValue := o.Labels[chartLabel]
		if chartValue == "" {
			chartValue = o.Labels[legacyChartLabel]
		}
		if name == "" || chartValue == "" {
			continue
		}
		ns := o.Annotations[releaseNamespaceAnnotation]
		if ns == "" {
			ns = o.Namespace
		}
		k := releaseKey{namespace: ns, name: name}
		g := groups[k]
		if g == nil {
			g = &inventoryGroup{charts: map[string]bool{}, appVersions: map[string]bool{}, instances: map[string]bool{}, images: map[string]bool{}}
			groups[k] = g
		}
		g.charts[chartValue] = true
		if v := o.Labels[appVersionLabel]; v != "" {
			g.appVersions[v] = true
		}
		if v := o.Labels[instanceLabel]; v != "" {
			g.instances[v] = true
		}
		for _, img := range o.Images {
			g.images[img] = true
		}
		if !o.Created.IsZero() && (g.firstCreated.IsZero() || o.Created.Before(g.firstCreated)) {
			g.firstCreated = o.Created
		}
		if o.HelmUpdated.After(g.lastHelmUpdate) {
			g.lastHelmUpdate = o.HelmUpdated
		}
	}

	out := make([]InventoryRelease, 0, len(groups))
	for k, g := range groups {
		ir := InventoryRelease{Release: k.name, Namespace: k.namespace, Status: "unknown"}
		deployed := g.lastHelmUpdate
		if deployed.IsZero() {
			deployed = g.firstCreated
		}
		if !deployed.IsZero() {
			ir.DeployedAt = deployed.UTC()
		}
		charts := sortedKeys(g.charts)
		ir.ChartsSeen, ir.ChartsSeenTotal = capped(charts, maxInventoryChartsSeen)
		if len(charts) == 1 {
			if name, ver, ok := splitChartLabel(charts[0]); ok {
				ir.Chart = &InventoryChart{Name: name, Version: ver}
			}
		}
		if len(g.appVersions) == 1 {
			ir.AppVersionLabel = sortedKeys(g.appVersions)[0]
		}
		if len(g.instances) == 1 {
			ir.InstanceLabel = sortedKeys(g.instances)[0]
		}
		ir.Images, ir.ImagesTotal = capped(sortedKeys(g.images), maxInventoryImages)
		out = append(out, ir)
	}
	sortReleases(out)
	return out
}

// capped returns at most n items and, when it cut the list, the original
// length (0 otherwise, so the field is omitted).
func capped(items []string, n int) ([]string, int) {
	if len(items) <= n {
		return items, 0
	}
	return items[:n], len(items)
}

func sortedKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func sortReleases(rs []InventoryRelease) {
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].Namespace != rs[j].Namespace {
			return rs[i].Namespace < rs[j].Namespace
		}
		return rs[i].Release < rs[j].Release
	})
}
