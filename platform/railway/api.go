package railway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	segjson "github.com/segmentio/encoding/json"
)

// This file holds every request the package can send, each with the place its shape comes from. "Schema" is the live public schema at https://backboard.railway.com/graphql/v2, introspected on 2026-12-24 17:06 UTC. "CLI" is github.com/railwayapp/cli at commit 3124fb465b30efec42e96aaf9e0b66a0aba9bb93 (2026-12-18). All documents below were validated against that schema.
//
// Every write but opCancel names one environment. Four calls that look simpler are left out on purpose. serviceCreate and serviceInstanceUpdate write to every environment that is not a fork, by their own descriptions in the schema. environmentPatchCommitStaged ships whatever is waiting in the dashboard. projectDelete is never needed.

// Schema: Query.projectToken, "Get a single project token by the value in the header". CLI: src/gql/queries/strings/ProjectToken.graphql.
var opToken = operation{name: "ProjectToken", query: `query ProjectToken {
  projectToken { projectId environment { id name } }
}`}

// Schema: Project.environments. CLI: src/gql/queries/strings/Project.graphql.
var opEnvironments = operation{name: "Environments", query: `query Environments($project: String!) {
  project(id: $project) { environments(first: 1000) { edges { node { id name } } } }
}`}

// Schema: Environment.config, configEtag and iacPartials; Query.environmentStagedChanges. CLI: iac_environment_query, fetch_staged_patch and fill_name_maps in src/iac/engine.rs.
//
// decryptVariables returns every value that is not sealed, which is what makes an unchanged secret an empty plan.
var opSnapshot = operation{name: "Snapshot", query: `query Snapshot($project: String!, $environment: String!) {
  environment(id: $environment) { id name projectId configEtag iacPartials config(decryptVariables: true) }
  environmentStagedChanges(environmentId: $environment) { status patch }
  project(id: $project) { services(first: 1000) { edges { node { id name } } } }
}`}

// opGuard is the part of opSnapshot that is read again just before a write.
var opGuard = operation{name: "Guard", query: `query Guard($environment: String!) {
  environment(id: $environment) { configEtag iacPartials }
  environmentStagedChanges(environmentId: $environment) { status patch }
}`}

// Schema: Query.deployments and Query.domains. CLI: src/gql/queries/strings/Deployments.graphql and Domains.graphql. The newest deployments come first: "Get latest active deployment" at docs.railway.com/integrations/api/manage-deployments asks for the first one only.
var opService = operation{name: "Service", query: `query Service($project: String!, $environment: String!, $service: String!, $first: Int!) {
  deployments(first: $first, input: { projectId: $project, environmentId: $environment, serviceId: $service }) {
    edges { node { ` + deploymentFields + ` } }
  }
  domains(projectId: $project, environmentId: $environment, serviceId: $service) {
    serviceDomains { id domain targetPort }
    customDomains { domain }
  }
}`}

// Schema: Deployment. Where the image sits inside the untyped meta is not documented; see deployment.image.
const deploymentFields = `id status createdAt serviceId environmentId deploymentStopped statusUpdatedAt meta instances { id status region }`

// Schema: Query.environmentPatches, "Get the patches for an environment", and PageInfo. The schema states no order. The patch is asked for without decryptVariables, because only names are needed.
var opPatches = operation{name: "Patches", query: `query Patches($environment: String!, $first: Int!, $after: String) {
  environmentPatches(environmentId: $environment, first: $first, after: $after) {
    edges { node { id status message createdAt appliedAt patch } }
    pageInfo { hasNextPage endCursor }
  }
}`}

// Schema: Query.environmentPatch.
var opPatch = operation{name: "Patch", query: `query Patch($environment: String!, $id: String!) {
  environmentPatch(environmentId: $environment, id: $id) { patch }
}`}

// Schema: Query.variables, "All variables"; the values are rendered unless unrendered is set.
var opVariables = operation{name: "Variables", query: `query Variables($project: String!, $environment: String!, $service: String!) {
  variables(projectId: $project, environmentId: $environment, serviceId: $service)
}`}

// Schema: Service.serviceInstances. It is deprecated in favour of Environment.serviceInstances, which would need one request per environment.
var opInstances = operation{name: "Instances", query: `query Instances($service: String!) {
  service(id: $service) { serviceInstances(first: 1000) { edges { node { environmentId } } } }
}`}

// Schema: Query.deployment.
var opDeployment = operation{name: "Deployment", query: `query Deployment($id: String!) {
  deployment(id: $id) { ` + deploymentFields + ` }
}`}

// Schema: Deployment.diagnosis (an untyped scalar), Query.deploymentEvents with DeploymentEventPayload.error, Query.deploymentLogs. CLI: the DeploymentEvents subscription, whose payload.error it prints when a deploy fails.
var opFailure = operation{name: "Failure", query: `query Failure($id: String!) {
  deployment(id: $id) { diagnosis }
  deploymentEvents(id: $id, first: 100) { edges { node { ` + eventFields + ` } } }
  deploymentLogs(deploymentId: $id, limit: 20) { ` + logFields + ` }
}`}

// Schema: DeploymentEvent, DeploymentEventPayload and DeploymentEventStep. CLI: src/commands/up/deployment_events.rs, which passes over the error of a step that was skipped.
const eventFields = `step createdAt completedAt payload { error skipped }`

// opSteps is what a listener asks once for what was before it. Schema: Query.deploymentEvents and Query.deploymentLogs.
var opSteps = operation{name: "Steps", query: `query Steps($id: String!, $limit: Int!) {
  deploymentEvents(id: $id, first: 100) { edges { node { ` + eventFields + ` } } }
  deploymentLogs(deploymentId: $id, limit: $limit) { ` + logFields + ` }
}`}

// Schema: Mutation.deploymentCancel, "Cancels a deployment". It is the one write that names no environment, because it takes nothing but the ID of a deployment, which belongs to one.
var opCancel = operation{name: "CancelDeployment", write: true, query: `mutation CancelDeployment($id: String!) {
  deploymentCancel(id: $id)
}`}

const logFields = `timestamp message tags { deploymentInstanceId }`

// Schema: Query.deploymentLogs; limit is at most 5000. CLI: fetch_deploy_logs in src/controllers/deployment.rs, which notes that the server returns limit+1 lines.
var opLogs = operation{name: "Logs", query: `query Logs($id: String!, $since: DateTime, $limit: Int!) {
  deploymentLogs(deploymentId: $id, startDate: $since, limit: $limit) { ` + logFields + ` }
}`}

// Schema: Subscription.deployment and Subscription.deploymentLogs. CLI: src/gql/subscriptions/strings/Deployment.graphql and DeploymentLogs.graphql.
var (
	opWatchDeployment = operation{name: "WatchDeployment", query: `subscription WatchDeployment($id: String!) {
  deployment(id: $id) { ` + deploymentFields + ` }
}`}
	opWatchLogs = operation{name: "WatchLogs", query: `subscription WatchLogs($id: String!, $limit: Int!) {
  deploymentLogs(deploymentId: $id, limit: $limit) { ` + logFields + ` }
}`}
	// Schema: Subscription.deploymentEvents. CLI: src/gql/subscriptions/strings/DeploymentEvents.graphql.
	opWatchEvents = operation{name: "WatchEvents", query: `subscription WatchEvents($id: String!) {
  deploymentEvents(id: $id) { ` + eventFields + ` }
}`}
)

// Schema: Mutation.environmentPreviewChangeSet, "Experimental: previews an intent-level RailwayChangeSet without side effects". CLI: preview_change_set in src/iac/engine.rs. It is a mutation in GraphQL terms only, so it may be repeated.
var opPreview = operation{name: "PreviewChangeSet", query: `mutation PreviewChangeSet($environment: String!, $input: JSON!) {
  environmentPreviewChangeSet(environmentId: $environment, input: $input) { changeSet diagnostics }
}`}

// Schema: Mutation.environmentApplyChangeSet, "Experimental: applies an intent-level RailwayChangeSet and returns operation results"; baseConfigEtag, "the apply is rejected if the environment has changed since". CLI: apply_change_set in src/iac/engine.rs.
var opApply = operation{name: "ApplyChangeSet", write: true, query: `mutation ApplyChangeSet($environment: String!, $input: JSON!, $message: String!, $etag: String!) {
  environmentApplyChangeSet(environmentId: $environment, input: $input, commitMessage: $message, baseConfigEtag: $etag, waitForCompletion: false) { ` + applyFields + ` }
}`}

// Schema: Query.environmentChangeSetApply. CLI: wait_for_apply in src/iac/engine.rs.
var opApplyStatus = operation{name: "ApplyStatus", query: `query ApplyStatus($environment: String!, $id: String!) {
  environmentChangeSetApply(environmentId: $environment, id: $id) { ` + applyFields + ` }
}`}

const applyFields = `id status deploymentId stagedPatchId diagnostics changes { kind path status }`

// Schema: Mutation.serviceInstanceDeployV2, "Deploy a service instance. Returns a deployment ID"; its environmentId is required and its description, unlike serviceInstanceUpdate's, names no other environment.
var opDeploy = operation{name: "Deploy", write: true, query: `mutation Deploy($environment: String!, $service: String!) {
  serviceInstanceDeployV2(environmentId: $environment, serviceId: $service)
}`}

// Schema: Mutation.serviceDelete: "When set, the service is deleted only in that environment; the service itself is deleted once no instances remain in any environment. When omitted, the service is deleted in every environment that is not a fork". CLI: src/gql/mutations/strings/ServiceDelete.graphql.
//
// A change set can delete too, but only this call states in the schema which environments it leaves alone.
var opDelete = operation{name: "DeleteService", write: true, query: `mutation DeleteService($environment: String!, $service: String!) {
  serviceDelete(environmentId: $environment, id: $service)
}`}

// Schema: Mutation.environmentIacPartialRelease, "Release resources from a named IaC partial without deleting, redeploying, or changing them". CLI: apply in src/iac/ownership.rs, which also always names the exact resources.
var opRelease = operation{name: "ReleaseOwnership", write: true, query: `mutation ReleaseOwnership($environment: String!, $partial: String!, $resources: [String!]!, $etag: String!) {
  environmentIacPartialRelease(environmentId: $environment, partial: $partial, resources: $resources, baseConfigEtag: $etag) { affectedResources }
}`}

// Schema: ServiceDomainCreateInput and ServiceDomainUpdateInput; both need an environmentId. CLI: src/commands/domain.rs. Change sets do not carry generated domains: "Generated Railway service domains are not included", docs.railway.com/infrastructure-as-code/reference.
var (
	opDomainCreate = operation{name: "CreateDomain", write: true, query: `mutation CreateDomain($environment: String!, $service: String!, $port: Int!) {
  serviceDomainCreate(input: { environmentId: $environment, serviceId: $service, targetPort: $port }) { domain }
}`}
	opDomainUpdate = operation{name: "UpdateDomain", write: true, query: `mutation UpdateDomain($environment: String!, $service: String!, $id: String!, $domain: String!, $port: Int!) {
  serviceDomainUpdate(input: { environmentId: $environment, serviceId: $service, serviceDomainId: $id, domain: $domain, targetPort: $port })
}`}
)

type connection[T any] struct {
	Edges []struct {
		Node T `json:"node"`
	} `json:"edges"`
	PageInfo struct { // asked for by opPatches only
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
}

func (c connection[T]) nodes() []T {
	out := make([]T, len(c.Edges))
	for i, e := range c.Edges {
		out[i] = e.Node
	}
	return out
}

type named struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// environmentConfig is the part of an environment's configuration this package reads. Source: https://backboard.railway.com/schema/environment.schema.json.
type environmentConfig struct {
	Services map[string]*serviceConfig `json:"services"`
}

type serviceConfig struct {
	IsDeleted  bool   `json:"isDeleted"`
	ConfigFile string `json:"configFile"`
	Source     struct {
		Image string `json:"image"`
		Repo  string `json:"repo"`
	} `json:"source"`
	Deploy       deployConfig                `json:"deploy"`
	Variables    map[string]*variable        `json:"variables"`
	VolumeMounts map[string]*json.RawMessage `json:"volumeMounts"`
}

type deployConfig struct {
	HealthcheckPath     string                   `json:"healthcheckPath"`
	HealthcheckType     string                   `json:"healthcheckType"`
	HealthcheckTimeout  int                      `json:"healthcheckTimeout"` // seconds
	StartCommand        string                   `json:"startCommand"`
	PreDeployCommand    commandLines             `json:"preDeployCommand"`
	PreDeployTimeout    int                      `json:"preDeployTimeoutSeconds"`
	NumReplicas         *int                     `json:"numReplicas"` // the older, region-free form the CLI still reads
	MultiRegionConfig   map[string]*regionConfig `json:"multiRegionConfig"`
	RegistryCredentials *struct {
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"registryCredentials"`
}

type regionConfig struct {
	NumReplicas *int `json:"numReplicas"`
}

type variable struct {
	Value    string `json:"value"`
	IsSealed bool   `json:"isSealed"`
}

// maskedValue stands in for a value Railway does not return. Source: MASKED_CREDENTIAL_VALUE in the CLI's src/iac/change_set.rs and variables_from_environment_config in compiler.rs, which also reads an empty string and a sealed variable as "unknown".
const maskedValue = "*****"

func masked(s string) bool { return s == "" || s == maskedValue }

func (v *variable) known() bool { return !v.IsSealed && !masked(v.Value) }

// equal reports whether v is known to hold want.
func (v *variable) equal(want string) bool {
	return !v.IsSealed && v.Value == want && want != maskedValue
}

// replicas returns the count and the regions that have one.
func (d deployConfig) replicas() (count int, regions []string) {
	for name, r := range d.MultiRegionConfig {
		if r != nil {
			regions = append(regions, name)
			if r.NumReplicas != nil {
				count += *r.NumReplicas
			} else {
				count++
			}
		}
	}
	if len(regions) == 0 {
		count = 1
		if d.NumReplicas != nil {
			count = *d.NumReplicas
		}
	}
	return count, regions
}

// staged is the environment's pending patch. Railway returns an empty placeholder when nothing waits, and the query "only returns STAGED/APPLYING patches". Source: staged_patch_is_nonempty and preexisting_staged_changes_note in the CLI's src/controllers/template_apply.rs; EnvironmentPatchStatus in the schema.
type staged struct {
	Status string          `json:"status"`
	Patch  json.RawMessage `json:"patch"`
}

func (s staged) applying() bool { return s.Status == "APPLYING" }

// waiting reports whether anything but an empty placeholder is there.
func (s staged) waiting() bool { return !emptyPatch(s.Patch) }

// emptyPatch follows staged_patch_is_nonempty in the CLI: a patch whose top-level parts are all empty is a placeholder.
func emptyPatch(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return true
	}
	var parts map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return false
	}
	for _, p := range parts {
		if s := strings.TrimSpace(string(p)); s != "null" && s != "{}" && s != "[]" {
			return false
		}
	}
	return true
}

type snapshot struct {
	Environment struct {
		ID          string            `json:"id"`
		Name        string            `json:"name"`
		ProjectID   string            `json:"projectId"`
		ConfigEtag  string            `json:"configEtag"`
		IacPartials map[string]string `json:"iacPartials"`
		Config      environmentConfig `json:"config"`
	} `json:"environment"`
	Staged  staged `json:"environmentStagedChanges"`
	Project struct {
		Services connection[named] `json:"services"`
	} `json:"project"`
}

type deployment struct {
	ID            string          `json:"id"`
	Status        string          `json:"status"`
	CreatedAt     time.Time       `json:"createdAt"`
	StatusSince   *time.Time      `json:"statusUpdatedAt"`
	ServiceID     string          `json:"serviceId"`
	EnvironmentID string          `json:"environmentId"`
	Stopped       bool            `json:"deploymentStopped"`
	Meta          json.RawMessage `json:"meta"`
	Instances     []instance      `json:"instances"`
}

// instance is one replica of a deployment. Schema: DeploymentDeploymentInstance, whose region may be null.
type instance struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Region string `json:"region"`
}

// image is the image the deployment ran, or empty if Railway does not say. DeploymentMeta has no published shape: the CLI reads serviceManifest from it (region_data_from_deployment_meta in src/controllers/regions.rs) but never an image, so both likely places are tried and neither is relied on.
func (d deployment) image() string {
	var meta struct {
		Image    string `json:"image"`
		Manifest struct {
			Source struct {
				Image string `json:"image"`
			} `json:"source"`
		} `json:"serviceManifest"`
	}
	_ = json.Unmarshal(d.Meta, &meta) // another shape means the image is unknown
	return cmp.Or(meta.Image, meta.Manifest.Source.Image)
}

// The groups of DeploymentStatus. Source: the schema's enum, is_stable_status and is_in_progress_status in the CLI's src/commands/output/service_summary.rs, and docs.railway.com/deployments/reference#deployment-states.
func (d deployment) up() bool      { return d.Status == "SUCCESS" || d.Status == "SLEEPING" }
func (d deployment) failed() bool  { return d.Status == "FAILED" || d.Status == "CRASHED" }
func (d deployment) removed() bool { return d.Status == "REMOVED" || d.Status == "REMOVING" }

// ended reports a deployment that will not start serving by itself any more.
func (d deployment) ended() bool { return d.failed() || d.removed() || d.Status == "SKIPPED" }

type serviceDomain struct {
	ID         string `json:"id"`
	Domain     string `json:"domain"`
	TargetPort *int   `json:"targetPort"`
}

type serviceState struct {
	Deployments connection[deployment] `json:"deployments"`
	Domains     struct {
		Service []serviceDomain `json:"serviceDomains"`
		Custom  []struct {
			Domain string `json:"domain"`
		} `json:"customDomains"`
	} `json:"domains"`
}

type patch struct {
	ID        string             `json:"id"`
	Status    string             `json:"status"`
	Message   string             `json:"message"`
	CreatedAt time.Time          `json:"createdAt"`
	AppliedAt *time.Time         `json:"appliedAt"`
	Patch     environmentTouched `json:"patch"`
}

func (p patch) time() time.Time {
	if p.AppliedAt != nil {
		return *p.AppliedAt
	}
	return p.CreatedAt
}

// environmentTouched reads which parts of an environment a patch touches, without its values.
type environmentTouched map[string]json.RawMessage

// services returns the keys of the services the patch touches.
func (t environmentTouched) services() map[string]json.RawMessage {
	var out map[string]json.RawMessage
	_ = segjson.Unmarshal(t["services"], &out) // anything but an object touches no service
	return out
}

type applyResult struct {
	ID            string          `json:"id"`
	Status        string          `json:"status"`
	DeploymentID  string          `json:"deploymentId"`
	StagedPatchID string          `json:"stagedPatchId"`
	Diagnostics   json.RawMessage `json:"diagnostics"`
	Changes       []appliedChange `json:"changes"`
}

type appliedChange struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Status string `json:"status"`
}

type logEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Message   string    `json:"message"`
	Tags      *struct {
		Instance string `json:"deploymentInstanceId"`
	} `json:"tags"`
}

func (l logEntry) instance() string {
	if l.Tags == nil {
		return ""
	}
	return l.Tags.Instance
}

func (t *Target) service(ctx context.Context, c client, env, service string, first int) (serviceState, error) {
	var s serviceState
	err := c.do(ctx, opService, map[string]any{"project": t.cfg.Project, "environment": env, "service": service, "first": first}, &s)
	return s, err
}

func (t *Target) deployment(ctx context.Context, c client, env, id string) (deployment, error) {
	var out struct {
		Deployment deployment `json:"deployment"`
	}
	if err := c.do(ctx, opDeployment, map[string]any{"id": id}, &out); err != nil {
		return deployment{}, err
	}
	if out.Deployment.EnvironmentID != env {
		return deployment{}, errOtherEnvironment
	}
	return out.Deployment, nil
}

var errOtherEnvironment = errors.New("the deployment belongs to another environment")
