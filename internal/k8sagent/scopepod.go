package k8sagent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/eirueimi/unified-cd/internal/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// scopeMountPath is the fixed mount path for a scope pod's private scratch
// volume, mounted by both the step container and the artifact sidecar.
const scopeMountPath = "/workspace"

// scopeKey returns the identity of a scoped step's scope pod within a claim:
// scope pods are keyed by (ScopeID, MatrixKey) so distinct matrix variants of
// the same uses-scope get their own isolated pod, mirroring the host agent's
// scopeManager key. The NUL separator avoids accidental collisions between a
// ScopeID/MatrixKey pair and another pair whose concatenation happens to
// coincide.
func scopeKey(step api.ClaimStep) string { return step.ScopeID + "\x00" + step.MatrixKey }

// scopeKeyLabelKey and scopeKeyAnnotation carry a scope pod's scopeKey so a
// takeover agent can re-adopt the pod by label. The label holds a hash because
// the key contains characters a label value cannot; the annotation holds the key
// itself.
const (
	scopeKeyLabelKey   = "unified-cd/scopeKey"
	scopeKeyAnnotation = "unified-cd/scopeKey"
)

// scopeKeyLabel is the label value for a scopeKey: the first 40 hex characters
// of its SHA-256 (fits the 63-character label limit).
func scopeKeyLabel(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:40]
}

// stampScopeKey labels and annotates pod with its scope's key.
func stampScopeKey(pod *corev1.Pod, key string) {
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Labels[scopeKeyLabelKey] = scopeKeyLabel(key)
	pod.Annotations[scopeKeyAnnotation] = key
}

// buildScopePod builds a dedicated, isolated pod for a uses-level
// runsIn.image scope: a "step" container running the scope image (kept
// alive via the shared ucdKeepAliveArgv() — the injected ucd-sh shim's pause
// subcommand, see injectUcdShim — so scope steps can be exec'd into it) and,
// when configured, the artifact sidecar — both mounting the SAME private
// `emptyDir` scratch volume named "workspace". Unlike BuildPod, this pod
// intentionally has NO outer-workspace PVC: the scratch volume is scoped to
// this pod only and is discarded when the pod is torn down, isolating the
// scope's filesystem from the run's shared workspace.
//
// shimImage is the image the prepended ucd-shim init container runs (see
// injectUcdShim) — normally cfg.ShimImage, threaded through exactly like
// BuildPod's shimImage parameter, so a uses-scope pod gets the same /.ucd
// shim carrier as the run/pooled pod: a uses-scope step is itself an
// exec-target container and needs ucd-sh just like every other one.
//
// resources is set on the "step" container only (the artifact sidecar, when
// present, is unaffected) — it comes from the uses: step's
// runsIn.resources.limits via toResourceRequirements(&dsl.ResourceSpec{
// Limits: step.ScopeResourceLimits}); requests is always empty here, since
// runsIn.resources.requests is rejected at apply time (internal/dsl/parse.go)
// and never reaches a claim. A zero-value ResourceRequirements (no
// resources: declared) is a no-op on the container, matching the pre-wiring
// behavior.
func buildScopePod(runID, namespace, scopeID, image string, env map[string]string, sidecar SidecarSpec, shimImage string, resources corev1.ResourceRequirements) *corev1.Pod {
	suffix := runID
	if len(suffix) > 16 {
		suffix = suffix[:16]
	}

	// Deterministic, sorted env for a stable PodSpec (and stable tests).
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	envVars := make([]corev1.EnvVar, 0, len(keys))
	for _, k := range keys {
		envVars = append(envVars, corev1.EnvVar{Name: k, Value: env[k]})
	}

	scratchMount := corev1.VolumeMount{Name: "workspace", MountPath: scopeMountPath}

	containers := []corev1.Container{{
		Name:         "step",
		Image:        image,
		Command:      ucdKeepAliveArgv(),
		Env:          envVars,
		WorkingDir:   scopeMountPath,
		VolumeMounts: []corev1.VolumeMount{scratchMount},
		Resources:    resources,
	}}

	var sidecarVols []corev1.Volume
	if sidecar.Image != "" {
		var sc corev1.Container
		sc, sidecarVols = buildArtifactSidecarContainer(sidecar)
		sc.VolumeMounts = append(sc.VolumeMounts, scratchMount)
		containers = append(containers, sc)
	}

	volumes := []corev1.Volume{
		{
			Name:         "workspace",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
	}
	volumes = append(volumes, sidecarVols...)

	automountOff := false
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: fmt.Sprintf("ucd-scope-%s-", suffix),
			Namespace:    namespace,
			Labels: map[string]string{
				"app":              "unified-cd-agent",
				"unified-cd/runId": runID,
			},
			Annotations: map[string]string{
				"unified-cd/scopeId": scopeID,
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    containers,
			Volumes:       volumes,
			// Names no ServiceAccount, so it would run as the namespace's
			// default account; its token is not for job code (see BuildPod).
			AutomountServiceAccountToken: &automountOff,
		},
	}

	// Reuse the exact same /.ucd shim carrier pattern BuildPod uses
	// (Component 3 of the step-shell-shim design spec) instead of
	// duplicating its init-container/volume/mount literals here: prepends
	// the ucd-shim init container and mounts the ucd-tools volume on every
	// container in pod.Spec — here, "step" and the scope's own artifact
	// sidecar (when configured).
	injectUcdShim(&pod.Spec, shimImage)

	return pod
}
