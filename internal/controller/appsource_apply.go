package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/store"
)

// errStoreWrite wraps a failure from the store layer. The reconciler aborts the
// whole sync on this (infrastructure failure) but skips the single file on any
// other error (parse failure, unknown kind).
var errStoreWrite = errors.New("store write failed")

// probeKind reads only the top-level "kind" field of a YAML document.
func probeKind(doc []byte) string {
	var probe struct {
		Kind string `yaml:"kind"`
	}
	_ = yaml.Unmarshal(doc, &probe)
	return probe.Kind
}

// probeName reads only the "metadata.name" field of a YAML document. Used to
// detect duplicate {kind,name} resources before applyResource writes to the
// store, so the first file (in sorted order) wins.
func probeName(doc []byte) string {
	var probe struct {
		Metadata struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
	}
	_ = yaml.Unmarshal(doc, &probe)
	return probe.Metadata.Name
}

// applyResource parses one synced document by kind and upserts it, returning metadata.name.
// Parse/unknown-kind failures return a bare error (skippable); store failures are
// wrapped with errStoreWrite (abort). Never panics.
func applyResource(ctx context.Context, st store.Store, kind, dir string, doc []byte) (string, error) {
	switch kind {
	case "Job":
		job, err := dsl.Parse(strings.NewReader(string(doc)))
		if err != nil {
			return "", err
		}
		if job.Metadata.Annotations == nil {
			job.Metadata.Annotations = map[string]string{}
		}
		job.Metadata.Annotations["path"] = dir
		specJSON, err := json.Marshal(job.Spec)
		if err != nil {
			return "", err
		}
		name := job.Metadata.QualifiedName()
		// This path has no server handle, so the gauge shape cache is not
		// invalidated here; it refreshes by TTL and on a lookup miss.
		// A conflicting metric definition is skippable like any invalid document;
		// a failure to run the check itself is a store failure and aborts.
		if err := checkMetricConflicts(ctx, st, name, job.Spec); err != nil {
			var conflict *metricConflictError
			if errors.As(err, &conflict) {
				return "", err
			}
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		if _, err := st.UpsertJob(ctx, name, job.APIVersion, specJSON, store.JobMeta{Labels: job.Metadata.Labels, Annotations: job.Metadata.Annotations}); err != nil {
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		return name, nil
	case "Schedule":
		sc, err := dsl.ParseSchedule(strings.NewReader(string(doc)))
		if err != nil {
			return "", err
		}
		if _, err := st.UpsertSchedule(ctx, sc.Metadata.Name, sc.Spec.Cron, sc.Spec.Job, sc.Spec.Params); err != nil {
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		return sc.Metadata.Name, nil
	case "WebhookReceiver":
		wr, err := dsl.ParseWebhookReceiver(strings.NewReader(string(doc)))
		if err != nil {
			return "", err
		}
		specJSON, err := json.Marshal(wr.Spec)
		if err != nil {
			return "", err
		}
		if _, err := st.UpsertWebhookReceiver(ctx, wr.Metadata.Name, specJSON); err != nil {
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		return wr.Metadata.Name, nil
	case "GitCredential":
		gc, err := dsl.ParseGitCredential(strings.NewReader(string(doc)))
		if err != nil {
			return "", err
		}
		stored, err := gitCredentialFromDSL(gc)
		if err != nil {
			return "", err
		}
		if err := checkSecretNamespaceCollision(ctx, st, stored); err != nil {
			if errors.Is(err, errNameCollision) {
				return "", err
			}
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		if err := st.UpsertGitCredential(ctx, stored); err != nil {
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		return gc.Metadata.Name, nil
	case "AppSource":
		as, err := dsl.ParseAppSource(strings.NewReader(string(doc)))
		if err != nil {
			return "", err
		}
		specJSON, err := json.Marshal(as.Spec)
		if err != nil {
			return "", err
		}
		if _, err := st.UpsertAppSource(ctx, as.Metadata.Name, specJSON); err != nil {
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		return as.Metadata.Name, nil
	case "Vars":
		// Deliberately no cross-manifest collision check here — contrast
		// handleApplyVars in api_vars.go, which runs dsl.CheckVarsCollision.
		// A Git sync applies many documents in one pass; rejecting the second
		// of two colliding manifests would leave the sync half-applied, with
		// an error naming a manifest the operator may never have touched, and
		// the next reconcile would hit the same error again. The collision
		// check belongs on the interactive `unified-cli apply` path, where an
		// author is present to read the error and fix it.
		v, err := dsl.ParseVars(strings.NewReader(string(doc)))
		if err != nil {
			return "", err
		}
		specJSON, err := json.Marshal(v.Spec)
		if err != nil {
			return "", err
		}
		if _, err := st.UpsertVars(ctx, v.Metadata.Name, specJSON); err != nil {
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		return v.Metadata.Name, nil
	case "AgentVolume":
		av, err := dsl.ParseAgentVolume(strings.NewReader(string(doc)))
		if err != nil {
			return "", err
		}
		specJSON, err := json.Marshal(av.Spec)
		if err != nil {
			return "", err
		}
		if err := st.UpsertAgentVolume(ctx, av.Metadata.Name, specJSON); err != nil {
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		return av.Metadata.Name, nil
	case "PodTemplate":
		pt, err := dsl.ParsePodTemplate(strings.NewReader(string(doc)))
		if err != nil {
			return "", err
		}
		specJSON, err := json.Marshal(pt.Spec)
		if err != nil {
			return "", err
		}
		if err := st.UpsertPodTemplate(ctx, pt.Metadata.Name, specJSON); err != nil {
			return "", fmt.Errorf("%w: %v", errStoreWrite, err)
		}
		return pt.Metadata.Name, nil
	default:
		return "", fmt.Errorf("unsupported kind %q", kind)
	}
}

// deleteResource removes a previously-managed resource by kind and name.
// For kind "AppSource" this deletes only the app_sources row (non-cascading).
func deleteResource(ctx context.Context, st store.Store, kind, name string) error {
	switch kind {
	case "Job":
		return st.DeleteJob(ctx, name)
	case "Schedule":
		return st.DeleteSchedule(ctx, name)
	case "WebhookReceiver":
		return st.DeleteWebhookReceiver(ctx, name)
	case "GitCredential":
		return st.DeleteGitCredential(ctx, name)
	case "AppSource":
		return st.DeleteAppSource(ctx, name)
	case "Vars":
		return st.DeleteVars(ctx, name)
	case "AgentVolume":
		return st.DeleteAgentVolume(ctx, name)
	case "PodTemplate":
		return st.DeletePodTemplate(ctx, name)
	default:
		return fmt.Errorf("unsupported kind %q", kind)
	}
}

// yamlDoc is one non-empty document of a multi-document YAML file.
type yamlDoc struct {
	n    int // 1-based position in the stream (empty documents count)
	data []byte
}

// yamlStreamError reports the 1-based document at which decoding failed.
type yamlStreamError struct {
	n   int
	err error
}

// splitYAMLDocuments splits a file into its non-empty YAML documents, the same
// way `ucd apply` does: each document is decoded as a yaml.Node, empty ones
// (a leading/trailing "---", comment-only documents) are skipped, and the rest
// are re-marshalled. If any document fails to decode, no documents are returned.
func splitYAMLDocuments(data []byte) ([]yamlDoc, *yamlStreamError) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []yamlDoc
	for n := 1; ; n++ {
		var node yaml.Node
		if err := dec.Decode(&node); err != nil {
			if err == io.EOF {
				return out, nil
			}
			return nil, &yamlStreamError{n: n, err: err}
		}
		if node.Kind == 0 || len(node.Content) == 0 || isNullScalar(node.Content[0]) {
			// Empty document: a bare "---" or a comment-only document.
			continue
		}
		b, err := yaml.Marshal(node.Content[0])
		if err != nil {
			return nil, &yamlStreamError{n: n, err: err}
		}
		out = append(out, yamlDoc{n: n, data: b})
	}
}

// isNullScalar reports whether n is the implicit null of an empty document
// (empty value, !!null tag), as opposed to an explicit "null" or "~".
func isNullScalar(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null" && n.Value == ""
}
