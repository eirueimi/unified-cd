package k8sagent

import (
	"context"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// inlineTemplate builds an unnamed (inline) reuse podTemplate whose primary
// container runs the given image. Two calls with the same image are equal in
// value but distinct in identity — exactly what poolKey must treat as "the
// same pod shape".
func inlineTemplate(image string) *dsl.JobPodTemplate {
	return &dsl.JobPodTemplate{
		Reuse: true,
		Spec: map[string]any{
			"containers": []any{
				map[string]any{"name": "job", "image": image},
			},
		},
	}
}

func TestPoolKey_Deterministic(t *testing.T) {
	// Equal-valued but separately constructed inputs must hash identically,
	// including across repeated calls (Restore depends on this stability).
	k1 := poolKey(inlineTemplate("golang:1.24-alpine"), "fallback:img", SidecarSpec{Image: "sidecar:img"}, testShimImage)
	k2 := poolKey(inlineTemplate("golang:1.24-alpine"), "fallback:img", SidecarSpec{Image: "sidecar:img"}, testShimImage)
	assert.Equal(t, k1, k2)
	assert.Len(t, k1, 32, "truncated sha256 hex digest (16 bytes)")
}

// A pooled pod carries the controller URL its sidecar talks to, so a pod built
// for one controller must not be reused for another.
func TestPoolKey_DistinguishesSidecarControllerURL(t *testing.T) {
	k1 := poolKey(inlineTemplate("golang:1.24-alpine"), "fallback:img", SidecarSpec{Image: "sidecar:img", ControllerURL: "https://a.example"}, testShimImage)
	k2 := poolKey(inlineTemplate("golang:1.24-alpine"), "fallback:img", SidecarSpec{Image: "sidecar:img", ControllerURL: "https://b.example"}, testShimImage)
	k1b := poolKey(inlineTemplate("golang:1.24-alpine"), "fallback:img", SidecarSpec{Image: "sidecar:img", ControllerURL: "https://a.example"}, testShimImage)
	assert.NotEqual(t, k1, k2)
	assert.Equal(t, k1, k1b)
}

func TestPoolKey_DistinguishesInlineSpecs(t *testing.T) {
	// Two unnamed inline templates share templateName "" — the old
	// template-name pool key collided them. Differing only in container
	// image, they must produce different keys.
	kGo := poolKey(inlineTemplate("golang:1.24-alpine"), "fallback:img", SidecarSpec{}, testShimImage)
	kNode := poolKey(inlineTemplate("node:22-alpine"), "fallback:img", SidecarSpec{}, testShimImage)
	assert.NotEqual(t, kGo, kNode)

	// And identical inline specs must produce the same key.
	kGo2 := poolKey(inlineTemplate("golang:1.24-alpine"), "fallback:img", SidecarSpec{}, testShimImage)
	assert.Equal(t, kGo, kGo2)
}

func TestPoolKey_DistinguishesNamedTemplateOverrides(t *testing.T) {
	resolved := &dsl.ResolvedPodTemplate{Template: map[string]any{
		"containers": []any{map[string]any{"name": "job", "image": "golang:1.24-alpine"}},
	}}
	plain := &dsl.JobPodTemplate{Name: "golang", Reuse: true, Resolved: resolved}
	overridden := &dsl.JobPodTemplate{Name: "golang", Reuse: true, Resolved: resolved, Override: &dsl.PodSpecPatch{
		Containers: []map[string]any{{"name": "job", "image": "golang:1.23-alpine"}},
	}}

	kPlain := poolKey(plain, "fallback:img", SidecarSpec{}, testShimImage)
	kOverridden := poolKey(overridden, "fallback:img", SidecarSpec{}, testShimImage)
	assert.NotEqual(t, kPlain, kOverridden,
		"same named template with a different per-job override is a different pod shape")
}

func TestPoolKey_DistinguishesNamedFromUnnamed(t *testing.T) {
	kUnnamed := poolKey(inlineTemplate("golang:1.24-alpine"), "fallback:img", SidecarSpec{}, testShimImage)
	resolved := &dsl.ResolvedPodTemplate{Template: map[string]any{
		"containers": []any{map[string]any{"name": "job", "image": "golang:1.24-alpine"}},
	}}
	kNamed := poolKey(&dsl.JobPodTemplate{Name: "golang", Reuse: true, Resolved: resolved}, "fallback:img", SidecarSpec{}, testShimImage)
	assert.NotEqual(t, kUnnamed, kNamed)
}

func TestPodPool_ClaimAndRelease(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)

	// First Claim creates a new Pod
	pod1, err := pool.ClaimPod(context.Background(), "run-001", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)
	assert.NotEmpty(t, pod1.PodName)
	assert.NotEmpty(t, pod1.PoolKey)

	// The created pod carries the pool-key annotation for Restore.
	created, err := fakeClient.CoreV1().Pods("default").Get(context.Background(), pod1.PodName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, pod1.PoolKey, created.Annotations[annoPoolKey])

	// Release the Pod (reuse: true)
	err = pool.ReleasePod(context.Background(), pod1, true)
	require.NoError(t, err)

	// Second Claim with identical inputs reuses the existing Pod
	pod2, err := pool.ClaimPod(context.Background(), "run-002", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)
	assert.Equal(t, pod1.PodName, pod2.PodName)
	assert.Equal(t, pod1.PoolKey, pod2.PoolKey)
}

// TestPodPool_ClaimPod_NoCrossServe is the regression test for the pool-key
// collision: two unnamed inline reuse templates both have templateName "",
// and the old template-name-keyed pool handed job B job A's idle pod — wrong
// image, wrong persisted workspace. A claim must only be served an idle pod
// whose pod-shape hash matches its own.
func TestPodPool_ClaimPod_NoCrossServe(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)

	// Job A: unnamed inline template, golang image. Claim then release →
	// idle pod sits in the pool under key-A.
	podA, err := pool.ClaimPod(context.Background(), "run-a", inlineTemplate("golang:1.24-alpine"), "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)
	require.NoError(t, pool.ReleasePod(context.Background(), podA, true))

	// Job B: also unnamed (templateName ""), but a DIFFERENT inline spec.
	// It must NOT be handed job A's pod — it creates a fresh one.
	podB, err := pool.ClaimPod(context.Background(), "run-b", inlineTemplate("node:22-alpine"), "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)
	assert.NotEqual(t, podA.PodName, podB.PodName, "distinct inline specs must never share a pod")
	assert.NotEqual(t, podA.PoolKey, podB.PoolKey)

	// Positive control: a claim with job A's exact inputs DOES reuse A's pod.
	podA2, err := pool.ClaimPod(context.Background(), "run-a2", inlineTemplate("golang:1.24-alpine"), "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)
	assert.Equal(t, podA.PodName, podA2.PodName)
}

func TestPodPool_ReleaseDeletes(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)

	pod, err := pool.ClaimPod(context.Background(), "run-001", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)

	// reuse: false → delete
	err = pool.ReleasePod(context.Background(), pod, false)
	require.NoError(t, err)

	pods, _ := fakeClient.CoreV1().Pods("default").List(context.Background(), metav1.ListOptions{})
	assert.Empty(t, pods.Items)
}

func TestPodPool_Restore_IdlePod(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)

	// Manually create an idle Pod annotated with the pool key a matching
	// claim will compute.
	key := poolKey(nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	pod, _ := BuildPod("run-existing", "default", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage, nil)
	pod.Annotations = map[string]string{
		annoPoolTemplate: "golang",
		annoPoolKey:      key,
		annoPoolStatus:   poolStatusIdle,
	}
	created, _ := fakeClient.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})

	err := pool.Restore(context.Background(), nil)
	require.NoError(t, err)

	// After Restore, the Pod should be retrievable from the pool
	claimed, err := pool.ClaimPod(context.Background(), "run-new", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)
	assert.Equal(t, created.Name, claimed.PodName)
	assert.Equal(t, key, claimed.PoolKey)
}

// TestPodPool_Restore_UnnamedTemplateReadopted covers the pool-key successor
// to the old unnamed-template delete-on-restart behavior: an idle pod from an
// unnamed (inline) reuse template — empty annoPoolTemplate — that carries the
// annoPoolKey pod-shape hash IS re-adoptable across an agent restart, because
// the pool is keyed by that hash, not by template name. It must be restored
// into the pool bucket for its key (not deleted, not leaked) and served to
// the next claim whose inputs hash to the same key.
func TestPodPool_Restore_UnnamedTemplateReadopted(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)

	jobTmpl := inlineTemplate("golang:1.24-alpine")
	key := poolKey(jobTmpl, "golang:1.24-alpine", SidecarSpec{}, testShimImage)

	idlePod, _ := BuildPod("run-idle-unnamed", "default", jobTmpl, "golang:1.24-alpine", SidecarSpec{}, testShimImage, nil)
	idlePod.Name = "ucd-run-idle-unnamed"
	idlePod.Annotations = map[string]string{
		annoPoolTemplate: "", // unnamed template — key comes from the hash
		annoPoolKey:      key,
		annoPoolStatus:   poolStatusIdle,
	}
	_, err := fakeClient.CoreV1().Pods("default").Create(context.Background(), idlePod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = pool.Restore(context.Background(), nil)
	require.NoError(t, err)

	// The pod sits in the pool under its annotated pool key.
	pool.mu.Lock()
	require.Len(t, pool.pods[key], 1)
	assert.Equal(t, "ucd-run-idle-unnamed", pool.pods[key][0].PodName)
	assert.Equal(t, key, pool.pods[key][0].PoolKey)
	pool.mu.Unlock()

	// It was NOT deleted from Kubernetes.
	_, err = fakeClient.CoreV1().Pods("default").Get(context.Background(), "ucd-run-idle-unnamed", metav1.GetOptions{})
	require.NoError(t, err, "re-adoptable pod must not be deleted on restart")

	// And a claim with matching inputs is served exactly this pod.
	claimed, err := pool.ClaimPod(context.Background(), "run-new", inlineTemplate("golang:1.24-alpine"), "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)
	assert.Equal(t, "ucd-run-idle-unnamed", claimed.PodName)
}

// TestPodPool_Restore_MissingPoolKeyDeleted covers pool-managed pods created
// by an agent build from before the pool was keyed by pod-shape hash: they
// carry annoPoolStatus but no annoPoolKey, so there is no key to re-adopt
// them under and guessing one would risk the exact wrong-pod collision the
// key exists to prevent. Restore must delete them (idle and in-use alike) —
// skipping them would leak them forever, since the GC's annoPoolStatus-based
// protection means nothing else ever deletes a pool-managed pod.
func TestPodPool_Restore_MissingPoolKeyDeleted(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)

	// Idle pool pod without a pool-key annotation (pre-pool-key build).
	idlePod, _ := BuildPod("run-idle-old", "default", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage, nil)
	idlePod.Name = "ucd-run-idle-old"
	idlePod.Annotations = map[string]string{
		annoPoolTemplate: "golang",
		annoPoolStatus:   poolStatusIdle,
	}
	_, err := fakeClient.CoreV1().Pods("default").Create(context.Background(), idlePod, metav1.CreateOptions{})
	require.NoError(t, err)

	// In-use pool pod without a pool-key annotation.
	inUsePod, _ := BuildPod("run-inuse-old", "default", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage, nil)
	inUsePod.Name = "ucd-run-inuse-old"
	inUsePod.Annotations = map[string]string{
		annoPoolTemplate: "",
		annoPoolStatus:   poolStatusInUse,
		annoPoolRunID:    "run-inuse-old",
	}
	_, err = fakeClient.CoreV1().Pods("default").Create(context.Background(), inUsePod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = pool.Restore(context.Background(), nil)
	require.NoError(t, err)

	// Neither pod was adopted into the pool's idle map...
	pool.mu.Lock()
	for key, idle := range pool.pods {
		assert.Empty(t, idle, "no pod should be adopted under key %q", key)
	}
	pool.mu.Unlock()

	// ...and both were deleted from Kubernetes, not left running forever.
	pods, err := fakeClient.CoreV1().Pods("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	for _, p := range pods.Items {
		assert.NotEqual(t, "ucd-run-idle-old", p.Name, "idle keyless pool pod must be reclaimed on restart")
		assert.NotEqual(t, "ucd-run-inuse-old", p.Name, "in-use keyless pool pod must be reclaimed on restart")
	}
}

// TestPodPool_ClaimPod_DeleteOnUpdateConflict tests Fix 1: when a popped idle
// pod fails to be marked in-use (due to a Get error, resource version conflict,
// or other failure), the pod must be deleted before creating a fresh one.
// Otherwise it leaks: invisible to evictExpired (walks the in-memory map only)
// and protected from orphan GC (poolManaged), it would persist until agent restart.
//
// We simulate the failure by deleting the pod from Kubernetes before ClaimPod
// tries to update it. When UpdatePodAnnotations does a Get, it will fail with
// "not found", which triggers the error path.
func TestPodPool_ClaimPod_DeleteOnUpdateConflict(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)

	// Seed the pool with an idle pod
	key := poolKey(inlineTemplate("golang:1.24-alpine"), "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	idlePod, _ := BuildPod("run-idle", "default", inlineTemplate("golang:1.24-alpine"), "golang:1.24-alpine", SidecarSpec{}, testShimImage, nil)
	idlePod.Name = "ucd-run-idle"
	idlePod.Annotations = map[string]string{
		annoPoolKey:      key,
		annoPoolStatus:   poolStatusIdle,
		annoPoolTemplate: "",
	}
	created, err := fakeClient.CoreV1().Pods("default").Create(context.Background(), idlePod, metav1.CreateOptions{})
	require.NoError(t, err)

	// Add it to the pool's in-memory map
	pool.mu.Lock()
	pool.pods[key] = append(pool.pods[key], &PooledPod{
		PodName:         created.Name,
		PoolKey:         key,
		ResourceVersion: created.ResourceVersion,
		IdleSince:       time.Time{},
	})
	pool.mu.Unlock()

	// Delete the pod from Kubernetes to simulate an update failure.
	// When ClaimPod tries to update the annotations, UpdatePodAnnotations will
	// do a Get, which will fail with "not found".
	err = fakeClient.CoreV1().Pods("default").Delete(context.Background(), created.Name, metav1.DeleteOptions{})
	require.NoError(t, err)

	// Claim a pod with matching inputs. Since the popped pod no longer exists,
	// the update will fail and trigger the fallback: delete (already gone) +
	// create new.
	claimed, err := pool.ClaimPod(context.Background(), "run-new", inlineTemplate("golang:1.24-alpine"), "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)

	// The claimed pod must be a NEW pod, not the deleted one
	assert.NotEqual(t, created.Name, claimed.PodName, "should have created a new pod after the conflicted one was not found")

	// The new pod should exist in Kubernetes
	_, err = fakeClient.CoreV1().Pods("default").Get(context.Background(), claimed.PodName, metav1.GetOptions{})
	require.NoError(t, err, "new claimed pod should exist in Kubernetes")

	// The pool is cleaned up (the stale entry was popped, not re-added)
	pool.mu.Lock()
	assert.Empty(t, pool.pods[key], "stale pod entry was removed from pool when it was popped")
	pool.mu.Unlock()
}

type fakeRunGetter struct{ run api.Run }

func (f fakeRunGetter) GetRun(context.Context, string) (api.Run, error) { return f.run, nil }

// inUsePooledPod creates an in-use pooled pod owned by runID in the fake client.
func inUsePooledPod(t *testing.T, fakeClient *fake.Clientset, runID string) *corev1.Pod {
	t.Helper()
	key := poolKey(nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	pod, _ := BuildPod(runID, "default", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage, nil)
	pod.Annotations = map[string]string{
		annoPoolTemplate: "golang",
		annoPoolKey:      key,
		annoPoolStatus:   poolStatusInUse,
		annoPoolRunID:    runID,
	}
	created, err := fakeClient.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	return created
}

func TestPoolRestore_KeepsInUsePodOfRunningDurableRun(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)
	created := inUsePooledPod(t, fakeClient, "run-durable")

	require.NoError(t, pool.Restore(context.Background(), fakeRunGetter{api.Run{ID: "run-durable", Status: api.RunRunning, Durable: true}}))

	got, err := fakeClient.CoreV1().Pods("default").Get(context.Background(), created.Name, metav1.GetOptions{})
	require.NoError(t, err, "a durable run's pod is left for takeover")
	assert.Equal(t, poolStatusInUse, got.Annotations[annoPoolStatus], "left untouched, still in use")
	claimed, err := pool.ClaimPod(context.Background(), "run-new", nil, "golang:1.24-alpine", SidecarSpec{}, testShimImage)
	require.NoError(t, err)
	assert.NotEqual(t, created.Name, claimed.PodName, "an in-use pod is not handed to another run")
}

func TestPoolRestore_DeletesInUsePodOfRunningNonDurableRun(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	pm := NewPodManager(fakeClient, "default", "golang:1.24-alpine")
	pool := NewPodPool(fakeClient, "default", pm)
	created := inUsePooledPod(t, fakeClient, "run-plain")

	require.NoError(t, pool.Restore(context.Background(), fakeRunGetter{api.Run{ID: "run-plain", Status: api.RunRunning}}))

	_, err := fakeClient.CoreV1().Pods("default").Get(context.Background(), created.Name, metav1.GetOptions{})
	require.Error(t, err, "a non-durable run's pod is deleted as before")
}
