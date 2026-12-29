package railway

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	segjson "github.com/segmentio/encoding/json"
	"github.com/tidwall/gjson"

	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// changeSet is Railway's RailwayChangeSet, version 1. The schema types it as JSON, so the only source for its form is the CLI: ChangeSet in src/iac/change_set.rs, and the tests in src/iac/tests.rs that fix the wire version.
type changeSet struct {
	Version     int      `json:"version"`
	Changes     []change `json:"changes"`
	Diagnostics []any    `json:"diagnostics"` // always sent by the CLI
	Partial     string   `json:"partial"`     // who owns the declared resources
	Declared    []string `json:"declared"`    // the resources this partial claims
}

// change has the fields the CLI gives each kind: diff_graphs_following, diff_variables and update in src/iac/change_set.rs.
type change struct {
	Kind         string `json:"kind"`
	Address      string `json:"address"`
	Path         string `json:"path"`
	Summary      string `json:"summary"`
	Severity     string `json:"severity"`
	DeployEffect string `json:"deployEffect"`

	Resource *resource `json:"resource,omitempty"` // resource.create
	Field    string    `json:"field,omitempty"`    // resource.update
	Variable string    `json:"variable,omitempty"` // variable.set and variable.delete
	Before   any       `json:"before,omitempty"`
	After    any       `json:"after,omitempty"`
	Previous any       `json:"previous,omitempty"` // variable.delete
}

// resource is a service node: service() and image() in the CLI's src/iac/tests.rs.
type resource struct {
	Address   string             `json:"address"`
	Type      string             `json:"type"`
	Kind      string             `json:"kind"`
	Name      string             `json:"name"`
	Source    imageSource        `json:"source"`
	Deploy    map[string]any     `json:"deploy,omitempty"`
	Variables map[string]literal `json:"variables,omitempty"`
}

type imageSource struct {
	Type  string `json:"type"`
	Image string `json:"image"`
}

type literal struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

func newLiteral(v string) literal { return literal{"literal", v} }

func address(app string) string { return "service." + app }

// partial is the owner this package records for one app. Each app has its own, so nothing the server does for "resources of this partial that are no longer declared" can reach a second app. Railway allows 1 to 64 characters of [a-zA-Z0-9._-]: PARTIAL_NAME in the CLI's src/iac/partial.rs.
func partial(app string) string { return "nsgo-deployer." + app }

func newChangeSet(app string, changes []change) changeSet {
	if changes == nil {
		changes = []change{} // claiming ownership alone still sends the list, as needs_partial_claim_apply makes the CLI do
	}
	return changeSet{Version: 1, Changes: changes, Diagnostics: []any{}, Partial: partial(app), Declared: []string{address(app)}}
}

func createService(app, image string, deploy map[string]any, vars map[string]string) change {
	r := &resource{Address: address(app), Type: "service", Kind: "docker-image", Name: app, Source: imageSource{"image", image}, Deploy: deploy, Variables: map[string]literal{}}
	for k, v := range vars {
		r.Variables[k] = newLiteral(v)
	}
	return change{Kind: "resource.create", Address: address(app), Path: "resources." + address(app), Summary: "Create service " + app, Severity: "safe", DeployEffect: "deploy", Resource: r}
}

// updateField changes one block of a service. The server reads the block as a sparse patch, where a key left out stays and null clears: networking_after_apply, warn_omitted_values_left_in_place and the test rotate_one_field_when_remote_is_masked in the CLI.
func updateField(app, field string, before, after any) change {
	return change{Kind: "resource.update", Address: address(app), Path: "resources." + address(app) + "." + field, Summary: "Update " + app + " " + field, Severity: "safe", DeployEffect: "deploy", Field: field, Before: before, After: after}
}

func setVariable(app, name, value string) change {
	return change{Kind: "variable.set", Address: address(app), Path: "resources." + address(app) + ".variables." + name, Summary: "Set variable " + app + "." + name, Severity: "safe", DeployEffect: "deploy", Variable: name, After: newLiteral(value)}
}

// deleteVariable sends the old value as "preserve", which is what the CLI sends for a value it has not read.
func deleteVariable(app, name string) change {
	return change{Kind: "variable.delete", Address: address(app), Path: "resources." + address(app) + ".variables." + name, Summary: "Delete variable " + app + "." + name, Severity: "destructive", DeployEffect: "deploy", Variable: name, Previous: map[string]string{"type": "preserve"}}
}

// target is what a change acts on, used to match Railway's preview against what was asked.
type target struct {
	Kind     string `json:"kind"`
	Address  string `json:"address"`
	Field    string `json:"field"`
	Variable string `json:"variable"`
}

func (c change) target() target { return target{c.Kind, c.Address, c.Field, c.Variable} }

// deploys reports whether Railway must start a deployment for these changes. A new number of replicas need not: "Railway scales your service without triggering a full redeploy", docs.railway.com/deployments/scaling. In December 2026 it did start one, so nothing may rely on either.
func deploys(changes []change) bool {
	return slices.ContainsFunc(changes, func(c change) bool {
		if c.Field != "deploy" {
			return true
		}
		deploy, _ := c.After.(map[string]any)
		for key := range deploy {
			if key != "numReplicas" && key != "multiRegionConfig" {
				return true
			}
		}
		return false
	})
}

// native renders the change set for people, with every variable masked unless show allows its name, and with values taken out of the start command and the pre-deploy command.
func native(cs changeSet, show func(name string) bool, values *redact.Redactor) json.RawMessage {
	cs.Changes = slices.Clone(cs.Changes)
	for i, c := range cs.Changes {
		if c.Kind == "variable.set" && !show(c.Variable) {
			cs.Changes[i].After = newLiteral(redact.Mask)
		}
		if deploy, ok := c.After.(map[string]any); ok {
			cs.Changes[i].After = maskDeploy(deploy, values)
		}
		if c.Resource != nil {
			r := *c.Resource
			r.Deploy = maskDeploy(r.Deploy, values)
			r.Variables = maps.Clone(r.Variables)
			for name := range r.Variables {
				if !show(name) {
					r.Variables[name] = newLiteral(redact.Mask)
				}
			}
			cs.Changes[i].Resource = &r
		}
	}
	out, err := segjson.Marshal(cs)
	if err != nil {
		return nil // only strings, numbers and maps of them go in
	}
	return out
}

func maskDeploy(deploy map[string]any, values *redact.Redactor) map[string]any {
	deploy = maps.Clone(deploy)
	if deploy["registryCredentials"] != nil { // else it is not there, or being removed
		deploy["registryCredentials"] = redact.Mask
	}
	if command, ok := deploy["startCommand"].(string); ok {
		deploy["startCommand"] = values.String(command)
	}
	if command, ok := deploy["preDeployCommand"].([]string); ok {
		deploy["preDeployCommand"] = []string{values.String(commandLines(command).String())}
	}
	return deploy
}

// record is this package's own note of what it set, kept in the commit message of each change set. It holds names, never values. Railway keeps it in the environment's history (EnvironmentPatch.message), where the running app does not see it.
//
// It is only ever used to allow more: without a readable record no variable is deleted and no old value is shown.
type record struct {
	created      bool     // the change set creates the service
	env, secrets []string // names this package gave a value
	command      bool     // this package set the start command
	release      bool     // this package set the pre-deploy command
	ran          bool     // a deployment that this package started ran a release command
	before       string   // the newest deployment before the last such one
	ports        []int    // where a domain set up for the app may still point: its port, and the one before until the domain has followed
	deploys      bool
	previous     string   // the newest deployment before a change set that deploys
	worked       []string // the last deployments that ran when something replaced them, oldest first; Railway itself forgets that
}

const recordTag = "nsgo-deployer/1"
const recordPrefix = "(" + recordTag + " "

// maxWorked keeps the message, which people see in the dashboard, short.
const maxWorked = 5

func (r record) message(app, title string) string {
	parts := []string{"app=" + app}
	if r.created {
		parts = append(parts, "created")
	}
	if len(r.env) > 0 {
		parts = append(parts, "env="+strings.Join(r.env, ","))
	}
	if len(r.secrets) > 0 {
		parts = append(parts, "secrets="+strings.Join(r.secrets, ","))
	}
	if r.command {
		parts = append(parts, "command")
	}
	if r.release {
		parts = append(parts, "release")
	}
	if r.ran {
		parts = append(parts, "ran="+r.before)
	}
	if len(r.ports) > 0 {
		ports := make([]string, len(r.ports))
		for i, p := range r.ports {
			ports[i] = strconv.Itoa(p)
		}
		parts = append(parts, "ports="+strings.Join(ports, ","))
	}
	if r.deploys {
		parts = append(parts, "previous="+r.previous)
	}
	if len(r.worked) > 0 {
		parts = append(parts, "worked="+strings.Join(r.worked, ","))
	}
	return title + " (" + recordTag + " " + strings.Join(parts, " ") + ")"
}

// parseRecord returns the record in a commit message, and false if there is none for app. The closing bracket is required, so a message that was cut short counts as no record.
func parseRecord(message, app string) (record, bool) {
	if !strings.HasSuffix(message, ")") {
		return record{}, false
	}
	i := strings.LastIndex(message, recordPrefix)
	if i < 0 {
		return record{}, false
	}
	body := message[i+len(recordPrefix) : len(message)-1]
	if strings.ContainsAny(body, "()") {
		return record{}, false
	}
	// Fast reject when the target app does not appear at all.
	if app != "" && !strings.Contains(body, "app="+app) {
		return record{}, false
	}
	var r record
	var owner string
	for part := range strings.FieldsSeq(body) {
		key, value, _ := strings.Cut(part, "=")
		switch key {
		case "app":
			owner = value
		case "created":
			r.created = true
		case "env":
			r.env = strings.Split(value, ",")
		case "secrets":
			r.secrets = strings.Split(value, ",")
		case "command":
			r.command = true
		case "release":
			r.release = true
		case "ran":
			r.ran, r.before = true, value
		case "ports":
			for p := range strings.SplitSeq(value, ",") {
				if n, err := strconv.Atoi(p); err == nil {
					r.ports = append(r.ports, n)
				}
			}
		case "previous":
			r.deploys, r.previous = true, value
		case "worked":
			r.worked = strings.Split(value, ",")
		}
	}
	return r, owner == app
}

// history is what the environment's past change sets say about one app.
type history struct {
	last   record    // the newest applied record, or the zero record
	known  bool      // last is real
	at     time.Time // when last was applied
	others int       // applied changes to the service after last, made by someone else
	theirs []string  // variables those changes set
	// theirCommand says that one of those changes set the start command, theirRelease the pre-deploy command.
	theirCommand, theirRelease bool
	newest                     struct {
		record
		services map[string]json.RawMessage
	} // the newest record, applied or not
	touched bool // the newest applied change set of ours that changed any service changed this one
	unread  bool // the history could not be read back to the last record
}

func readHistory(patches []patch, app, serviceID string) history {
	if !slices.IsSortedFunc(patches, func(a, b patch) int { return b.time().Compare(a.time()) }) {
		patches = slices.Clone(patches)
		slices.SortStableFunc(patches, func(a, b patch) int { return b.time().Compare(a.time()) })
	}
	var h history
	var found bool
	escapedServiceID := gjson.Escape(serviceID)
	var qbuf [128]byte
	var quotedServiceID []byte
	if serviceID != "" {
		quotedServiceID = segjson.AppendEscape(qbuf[:0], serviceID, 0)
	}
	for idx, p := range patches {
		r, ours := parseRecord(p.Message, app)
		firstOurs := false
		if ours && !found {
			found = true
			firstOurs = true
			h.newest.record, h.newest.services = r, p.Patch.services()
		}
		if p.Status != "COMMITTED" {
			continue
		}
		if ours {
			h.last, h.known, h.at = r, true, p.time()
			// Determine h.touched from the newest committed patch of ours that touched any service.
			var svcs map[string]json.RawMessage
			if firstOurs {
				svcs = h.newest.services
			} else {
				svcs = p.Patch.services()
			}
			if len(svcs) > 0 {
				_, h.touched = svcs[serviceID]
			} else {
				for _, earlier := range patches[idx+1:] {
					if earlier.Status != "COMMITTED" {
						continue
					}
					if _, eOurs := parseRecord(earlier.Message, app); !eOurs {
						continue
					}
					if eSvcs := earlier.Patch.services(); len(eSvcs) > 0 {
						_, h.touched = eSvcs[serviceID]
						break
					}
				}
			}
			return h
		}
		rawSvcs := bytes.TrimSpace(p.Patch["services"])
		if len(rawSvcs) == 0 || rawSvcs[0] != '{' || serviceID == "" {
			continue
		}
		if len(quotedServiceID) > 0 && bytes.IndexByte(rawSvcs, '\\') < 0 && !bytes.Contains(rawSvcs, quotedServiceID) {
			continue
		}
		svcRes := gjson.GetBytes(rawSvcs, escapedServiceID)
		if !svcRes.Exists() || !svcRes.IsObject() {
			continue
		}
		touchedOther := false
		svcRes.ForEach(func(k, v gjson.Result) bool {
			key := k.Str
			if key == "networking" {
				return true
			}
			touchedOther = true
			switch key {
			case "variables":
				if v.IsObject() {
					v.ForEach(func(vk, vv gjson.Result) bool {
						if vv.Type != gjson.Null {
							h.theirs = append(h.theirs, vk.Str)
						}
						return true
					})
				}
			case "deploy":
				if v.IsObject() {
					if sc := v.Get("startCommand"); sc.Exists() && sc.Type != gjson.Null {
						h.theirCommand = true
					}
					if pd := v.Get("preDeployCommand"); pd.Exists() && pd.Type != gjson.Null {
						h.theirRelease = true
					}
				}
			}
			return true
		})
		if touchedOther {
			h.others++
		}
	}
	h.others, h.theirs, h.theirCommand, h.theirRelease = 0, nil, false, false // nothing of ours to compare with
	return h
}

// ours reports whether this very service was deployed by us, although Railway records no owner: a first deploy stopped before Railway did, or Railway forgot it. When it applies two change sets at the same moment, it keeps the owners of only one.
func (h history) ours(app, serviceID string) bool {
	_, byID := h.newest.services[serviceID]
	_, byName := h.newest.services[app] // graph_to_environment_config in the CLI's src/iac/compiler.rs keys a new service by name
	return h.touched || h.newest.created && (byID || byName)
}

// diagnostic is one entry of the "diagnostics" JSON. Source: preview_diagnostics in the CLI's src/iac/engine.rs.
type diagnostic struct {
	Severity string `json:"severity"`
	Address  string `json:"address"`
	Path     string `json:"path"`
	Message  string `json:"message"`
}

// parseDiagnostics splits diagnostics into errors and the rest. An entry without a severity is an error, as in the CLI, and so is anything unreadable.
func parseDiagnostics(raw json.RawMessage) (errs, warnings []string) {
	if s := strings.TrimSpace(string(raw)); s == "" || s == "null" || s == "{}" {
		return nil, nil
	}
	var all []diagnostic
	if segjson.Unmarshal(raw, &all) != nil {
		return []string{"Railway reported problems in a form this version does not know"}, nil
	}
	for _, d := range all {
		text := d.Message
		if d.Path != "" {
			text = d.Path + ": " + text
		} else if d.Address != "" {
			text = d.Address + ": " + text
		}
		if d.Severity == "" || d.Severity == "error" {
			errs = append(errs, text)
		} else {
			warnings = append(warnings, text)
		}
	}
	return errs, warnings
}
