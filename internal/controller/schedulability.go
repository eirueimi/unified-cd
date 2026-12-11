package controller

import (
	"fmt"
	"slices"
	"strings"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
)

type Schedulability struct {
	RequiredCaps            []string   `json:"requiredCaps"`
	Selector                []string   `json:"selector"`
	Satisfiable             bool       `json:"satisfiable"`
	Reason                  string     `json:"reason,omitempty"`
	SelectorDependsOnParams bool       `json:"selectorDependsOnParams,omitempty"`
	RequiredVolumes         [][]string `json:"requiredVolumes,omitempty"`
	VolumesDependOnParams   bool       `json:"volumesDependOnParams,omitempty"`
	// IgnoredOnHost lists the pod settings a host agent would ignore for a
	// podTemplate.hostCompatible job ("<origin> sets <path>"). Informational: it
	// is set whether or not the job is satisfiable.
	IgnoredOnHost []string `json:"ignoredOnHost,omitempty"`
}

// EvaluateSchedulability reports whether at least one agent can run a job with
// this spec: an agent whose capabilities cover RequiredCaps (a legacy null-caps
// agent counts as {native, container}, matching the claim rule), whose labels cover the job's
// agentSelector, AND which advertises a candidate of every volume the job
// names. Selector entries containing "{{" resolve only at trigger time, so the
// label part is skipped and SelectorDependsOnParams is set. A volume whose
// candidates include a "{{" name is skipped the same way and sets
// VolumesDependOnParams.
//
// A volume name with no AgentVolume is deliberately not an apply-time error: a
// job may be applied before the volume it mounts is declared. The run stays
// Queued with a reason that names the volume: `no AgentVolume "X" is declared`
// when declaredVolumes (the names of every AgentVolume) lacks it, and
// `no agent declares volume "X"` when it is declared but no agent offers it
// ready. Whether a volume is currently free is the agent's business and is not
// judged here.
func EvaluateSchedulability(spec dsl.Spec, agents []api.AgentInfo, declaredVolumes map[string]bool) Schedulability {
	req := dsl.RequiredCaps(spec)
	// Only a pod a host agent can run has settings a host agent would ignore; a
	// pod pinned to Kubernetes by a never-droppable field is not run on a host.
	// Empty or null droppable keys drop nothing, so they are not listed here
	// even though RequiredCaps still asks for hostcompat for them.
	var ignored []string
	if req[0] != dsl.CapPod {
		ignored = dsl.HostDroppedPaths(spec.PodTemplate)
	}
	reqVols := dsl.RequiredVolumes(spec)
	vols, volsDependOnParams := judgeableVolumes(reqVols)
	sel := spec.AgentSelector
	dependsOnParams := false
	var staticSel []string
	for _, s := range sel {
		if strings.Contains(s, "{{") {
			dependsOnParams = true
			continue
		}
		staticSel = append(staticSel, s)
	}

	for _, a := range agents {
		if !capsCover(a.Capabilities, req) {
			continue
		}
		if !labelsCover(a.Labels, staticSel) {
			continue
		}
		if !volumesCover(a.Volumes, vols) {
			continue
		}
		return Schedulability{RequiredCaps: req, Selector: sel, Satisfiable: true, SelectorDependsOnParams: dependsOnParams,
			RequiredVolumes: reqVols, VolumesDependOnParams: volsDependOnParams, IgnoredOnHost: ignored}
	}

	reason := reasonNoAgent(agents, req, staticSel, vols, declaredVolumes, dsl.KubernetesOnlyReason(spec.PodTemplate))
	return Schedulability{RequiredCaps: req, Selector: sel, Satisfiable: false, Reason: reason, SelectorDependsOnParams: dependsOnParams,
		RequiredVolumes: reqVols, VolumesDependOnParams: volsDependOnParams, IgnoredOnHost: ignored}
}

// judgeableVolumes returns the candidate sets whose names are all literal. A
// set containing any "{{" candidate resolves only at queue time, so it is
// dropped and the second result reports that something was deferred.
func judgeableVolumes(sets [][]string) (judgeable [][]string, deferred bool) {
	for _, set := range sets {
		templated := false
		for _, name := range set {
			if strings.Contains(name, "{{") {
				templated = true
				break
			}
		}
		if templated {
			deferred = true
			continue
		}
		judgeable = append(judgeable, set)
	}
	return judgeable, deferred
}

// volumesCover reports whether an agent advertising agentVolumes satisfies
// every candidate set: an AND over the sets, each of them an OR over its
// candidates. Unlike capsCover, which holds a null-caps agent to the legacy
// host baseline (native and container, never pod) rather than letting it cover
// everything, there is no legacy fallback here: no agent ever predates volumes,
// so an agent that advertises none covers none. Neither function has a "nil
// covers anything" case, and capsCover must not regain one: it would let a
// host agent claim a pod run and silently drop its pod-level fields.
func volumesCover(agentVolumes []string, sets [][]string) bool {
	for _, set := range sets {
		if !setCovered(agentVolumes, set) {
			return false
		}
	}
	return true
}

// setCovered reports whether agentVolumes contains at least one candidate of set.
func setCovered(agentVolumes, set []string) bool {
	have := map[string]bool{}
	for _, v := range agentVolumes {
		have[v] = true
	}
	for _, name := range set {
		if have[name] {
			return true
		}
	}
	return false
}

// anyDeclared reports whether any candidate of set names an AgentVolume.
func anyDeclared(declared map[string]bool, set []string) bool {
	for _, name := range set {
		if declared[name] {
			return true
		}
	}
	return false
}

// setDeclaredBy reports whether any agent advertises any candidate of set.
func setDeclaredBy(agents []api.AgentInfo, set []string) bool {
	for _, a := range agents {
		if setCovered(a.Volumes, set) {
			return true
		}
	}
	return false
}

// capsCover reports whether an agent advertising agentCaps can run a run that
// requires the capabilities in required. A nil agent-cap set is an agent that
// never advertised any, so it is held to the legacy host baseline
// (dsl.LegacyAgentCapabilities), exactly as the claim SQL does with its
// COALESCE: it covers native and container, and never pod.
func capsCover(agentCaps, required []string) bool {
	if agentCaps == nil {
		agentCaps = dsl.LegacyAgentCapabilities()
	}
	// An agent row stored before the controller normalized capabilities still
	// lists pod without securitycontext; pod implies it.
	agentCaps = dsl.NormalizeCapabilities(agentCaps)
	set := map[string]bool{}
	for _, c := range agentCaps {
		set[c] = true
	}
	for _, r := range required {
		if !set[r] {
			return false
		}
	}
	return true
}

func labelsCover(agentLabels, selector []string) bool {
	set := map[string]bool{}
	for _, l := range agentLabels {
		set[l] = true
	}
	for _, s := range selector {
		if !set[s] {
			return false
		}
	}
	return true
}

func reasonNoAgent(agents []api.AgentInfo, req, sel []string, vols [][]string, declaredVolumes map[string]bool, podReason string) string {
	// A volume no agent advertises is the most specific answer and the one the
	// author can act on, so it is reported before the capability and label
	// reasons.
	for _, set := range vols {
		if setDeclaredBy(agents, set) {
			continue
		}
		// No AgentVolume defines any candidate: the author has nothing to wait
		// for until one is applied, which is a different fix from "no agent has
		// it ready".
		if !anyDeclared(declaredVolumes, set) {
			if len(set) == 1 {
				return fmt.Sprintf("no AgentVolume %q is declared", set[0])
			}
			return fmt.Sprintf("no AgentVolume is declared for any of the volumes %q", set)
		}
		if len(set) == 1 {
			return fmt.Sprintf("no agent declares volume %q", set[0])
		}
		return fmt.Sprintf("no agent declares any of the volumes %q", set)
	}
	// Distinguish "no agent has the capability" from "no agent matches the labels".
	capOK := false
	for _, a := range agents {
		if capsCover(a.Capabilities, req) {
			capOK = true
			break
		}
	}
	if !capOK {
		// A run that needs the podtemplate capability (a named template, or a
		// pod with volumes) is checked first: an agent that covers everything
		// else but lacks it is simply too old, even when it is the Kubernetes
		// agent a Kubernetes-only pod needs.
		if slices.Contains(req, dsl.CapPodTemplate) {
			without := slices.DeleteFunc(slices.Clone(req), func(c string) bool { return c == dsl.CapPodTemplate })
			for _, a := range agents {
				if capsCover(a.Capabilities, without) {
					return "no registered agent provides capability podtemplate; upgrade the agents to run jobs that name a podTemplate or declare pod volumes"
				}
			}
		}
		// A hostCompatible pod additionally needs hostcompat on a host agent; an
		// agent that covers everything else is a host agent that is too old.
		if slices.Contains(req, dsl.CapHostCompat) {
			without := slices.DeleteFunc(slices.Clone(req), func(c string) bool { return c == dsl.CapHostCompat })
			for _, a := range agents {
				if capsCover(a.Capabilities, without) {
					return "no registered agent provides capability hostcompat; upgrade the host agents to run jobs that set podTemplate.hostCompatible"
				}
			}
		}
		// Name the Kubernetes-only field that pinned the run to a pod agent.
		if podReason != "" && slices.Contains(req, dsl.CapPod) {
			return "requires a Kubernetes agent: " + podReason
		}
		return fmt.Sprintf("no registered agent provides capability %v", req)
	}
	labelOK := false
	for _, a := range agents {
		if capsCover(a.Capabilities, req) && labelsCover(a.Labels, sel) {
			labelOK = true
			break
		}
	}
	if !labelOK {
		return fmt.Sprintf("no registered agent matches labels %v", sel)
	}
	// Every volume is advertised somewhere and an agent fits the capability
	// and labels, yet no one agent has all the volumes. A run is claimed by
	// exactly one agent, so the sets cannot be satisfied across agents.
	return fmt.Sprintf("no single agent that provides capability %v and matches labels %v declares all of the volumes %q", req, sel, vols)
}
