package railway

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/nsgo-dev/nsgo-deployer"
)

// fake is Railway as this package understands it, because no account was available to try the real one. "Schema" is the public GraphQL schema and "CLI" is Railway's own CLI, at the versions named in api.go. A behaviour marked "Undecided" is not settled by either: the fake can do both, and tests run both.
//
// The project has two environments. Whatever a test does, the cleanup in newFake checks that every write named production and that staging did not change.
type fake struct {
	t    *testing.T
	srv  *httptest.Server
	http *http.Transport // its own, so that connections are reused

	mu       sync.Mutex
	envs     map[string]*fakeEnv
	services map[string]string // ID to name, for the whole project: Schema, Project.services
	seq      int
	clock    time.Time
	requests []fakeRequest
	commands []string // every run of a pre-deploy command, as "image: command"
	conns    map[*fakeConn]bool

	// Faults, by operation name; each is used up as it happens.
	lose     map[string]int                // runs, but the answer never arrives
	refuse   map[string]string             // answered with this error; stays
	throttle map[string][]string           // answered with 429 and these Retry-After values
	before   map[string]func(env *fakeEnv) // runs just before the operation, once

	// How this Railway behaves.
	script       []string              // the states a new deployment goes through
	applyLimit   int                   // apply only this many changes, then report partially_applied; 0 is all
	applyStatus  string                // the final status, if not "applied"
	noDeployment bool                  // changes start no deployment
	noClaim      bool                  // Undecided: an apply that stops early may not have recorded the owner
	claimLag     int                   // how many looks at the environment after an apply do not show the owner yet. Seen on Railway itself in December 2026.
	noImage      bool                  // Undecided: Deployment.meta may not hold the image
	previewKeeps bool                  // Undecided: the preview may keep a sealed variable or credentials it cannot compare
	pushNothing  bool                  // Undecided: a subscription may not start with the current state
	oneUpdate    string                // Undecided: of several updates of one block, only the "first" or the "last" may count
	hidesLogin   bool                  // Undecided: Railway may answer null instead of masked credentials
	noStreams    bool                  // WebSocket is out of reach
	leaky        bool                  // a new service appears in every environment, as serviceCreate would do it
	patchesUp    bool                  // Undecided: whether environmentPatches lists the oldest first
	noRegions    bool                  // Undecided: whether a replica says where it is; the Schema lets it be null
	fate         func(*fakeDeployment) // what happens to a deployment after it was seen up once
	delay        time.Duration         // how long the answer to a deployment query travels
	slowReplicas int                   // if set, scaling starts no deployment, as docs.railway.com/deployments/scaling has it, and this many deployment queries show the old number of replicas. Railway itself starts a deployment, seen in December 2026.
	keepClaim    bool                  // Undecided: deleting a service may leave its owner recorded
	echo         bool                  // errors, reasons and logs repeat every variable's value
	refs         map[string]string     // what references resolve to
	noEvents     bool                  // Undecided: whether Railway tells about the steps of a deployment
	allowStaging bool                  // the test changes staging on purpose
}

// owners is what a look at the environment shows of the owners.
func (e *fakeEnv) owners() map[string]string {
	if e.lag > 0 {
		e.lag--
		return e.unclaimed
	}
	return e.partials
}

type fakeEnv struct {
	id, name    string
	etag        int
	config      map[string]any    // Source: environment.schema.json
	partials    map[string]string // address to owner. Source: owner_of in the CLI's src/iac/partial.rs
	unclaimed   map[string]string // partials before the last apply, shown for the next lag looks
	lag         int
	staged      map[string]any // waiting in the dashboard
	stagedState string
	patches     []map[string]any
	deployments []*fakeDeployment
	domains     map[string][]map[string]any
	polls       int // left until the running apply is done
	result      map[string]any
}

type fakeDeployment struct {
	id, service, env, status, image string
	created                         time.Time
	instances                       []fakeInstance
	since                           time.Time // when the status changed
	seenUp                          bool
	pending                         []fakeInstance // what instances become after slowReplicas queries
	slow                            int
	logs                            []logEntry
	diagnosis, eventError           string
	events                          []map[string]any
	stop                            chan struct{} // closed when it is cancelled
}

type fakeInstance struct{ status, region string }

type fakeRequest struct {
	op    string
	query string
	vars  map[string]any
	raw   string
}

const (
	prod, staging   = "env-prod", "env-staging"
	projectID       = "proj-1"
	accountToken    = "account-token-MARKER"
	projectTokenVal = "project-token-MARKER"
)

func newFake(t *testing.T) *fake {
	f := &fake{
		t:        t,
		http:     &http.Transport{MaxIdleConnsPerHost: 10},
		services: map[string]string{"svc-other": "other"},
		clock:    time.Now().Add(-time.Minute),
		conns:    map[*fakeConn]bool{},
		lose:     map[string]int{},
		refuse:   map[string]string{},
		throttle: map[string][]string{},
		before:   map[string]func(*fakeEnv){},
		script:   []string{"INITIALIZING", "DEPLOYING", "SUCCESS"},
	}
	f.envs = map[string]*fakeEnv{prod: f.newEnv(prod, "production"), staging: f.newEnv(staging, "staging")}
	f.srv = httptest.NewServer(f)
	start := f.envs[staging].dump()
	t.Cleanup(func() {
		f.dropStreams()
		f.http.CloseIdleConnections()
		f.srv.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.allowStaging && f.envs[staging].dump() != start {
			t.Errorf("staging changed\n from %s\n to   %s", start, f.envs[staging].dump())
		}
		if f.envs[prod].config["services"].(map[string]any)["svc-other"] == nil {
			t.Error("a service of someone else is gone from production")
		}
		for _, r := range f.requests {
			f.checkRequest(r)
		}
	})
	return f
}

// checkRequest holds for every request of every test: a write names production, one service of ours, and nothing else.
func (f *fake) checkRequest(r fakeRequest) {
	if env, ok := r.vars["environment"]; ok && env != prod {
		f.t.Errorf("%s names environment %v", r.op, env)
	}
	if r.op == "CancelDeployment" { // which takes nothing but an ID
		if d := f.deployment(r.vars["id"].(string)); d.env != prod || f.services[d.service] == "other" {
			f.t.Errorf("cancelled deployment %s of %s", d.id, d.env)
		}
		return
	}
	if strings.HasPrefix(r.query, "mutation") && r.vars["environment"] != prod {
		f.t.Errorf("%s changes something without naming production", r.op)
	}
	input, ok := r.vars["input"].(map[string]any)
	if !ok {
		return
	}
	declared, _ := input["declared"].([]any)
	if len(declared) != 1 || input["partial"] != "nsgo-deployer."+strings.TrimPrefix(declared[0].(string), "service.") {
		f.t.Errorf("%s declares %v for %v", r.op, declared, input["partial"])
	}
	for _, c := range input["changes"].([]any) {
		if c.(map[string]any)["address"] != declared[0] {
			f.t.Errorf("%s changes %v but declares %v", r.op, c, declared)
		}
	}
	if r.op == "ApplyChangeSet" {
		if r.vars["etag"] == "" || r.vars["etag"] == nil {
			f.t.Error("a change set was applied without an etag")
		}
		if strings.Contains(r.vars["message"].(string), "MARKER") {
			f.t.Errorf("a secret is in the commit message %q", r.vars["message"])
		}
	}
}

func (f *fake) newEnv(id, name string) *fakeEnv {
	return &fakeEnv{
		id: id, name: name, etag: 1,
		partials: map[string]string{},
		domains:  map[string][]map[string]any{},
		config: map[string]any{"services": map[string]any{
			"svc-other": map[string]any{"source": map[string]any{"image": "other:1"}, "variables": map[string]any{"OTHER": map[string]any{"value": "other"}}},
		}},
	}
}

func (e *fakeEnv) dump() string {
	deployments := make([]string, len(e.deployments))
	for i, d := range e.deployments {
		deployments[i] = d.id + d.status
	}
	return asJSON([]any{e.etag, e.config, e.partials, e.staged, e.patches, e.domains, deployments})
}

func (e *fakeEnv) service(id string) map[string]any {
	s, _ := e.config["services"].(map[string]any)[id].(map[string]any)
	return s
}

func asJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// object converts v to plain JSON maps, which is how the fake stores everything.
func object(v any) map[string]any {
	var out map[string]any
	if err := json.Unmarshal([]byte(asJSON(v)), &out); err != nil {
		panic(err)
	}
	return out
}

// target returns a Target for production whose seconds last a millisecond.
func (f *fake) target(edit ...func(*Config)) *Target {
	f.t.Helper()
	cfg := Config{Token: deployer.NewSecret(accountToken), Project: projectID, Environment: "production", Transport: f}
	for _, e := range edit {
		e(&cfg)
	}
	target, err := New(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	target.api.unit = time.Millisecond
	return target
}

// RoundTrip sends what is meant for Railway to the test server, HTTP and WebSocket alike, and nothing anywhere else.
func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "backboard.railway.com" || r.URL.Path != "/graphql/v2" {
		return nil, fmt.Errorf("unexpected request to %s", r.URL)
	}
	to, _ := url.Parse(f.srv.URL)
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = "http", to.Host
	return f.http.RoundTrip(r)
}

func (f *fake) lock() func() { f.mu.Lock(); return f.mu.Unlock }

// newest returns the last deployment in production. A first deploy with more than one replica makes two.
func (f *fake) newest() *fakeDeployment { all := f.envs[prod].deployments; return all[len(all)-1] }

// count returns how often op was sent.
func (f *fake) count(op string) (n int) {
	defer f.lock()()
	for _, r := range f.requests {
		if r.op == op {
			n++
		}
	}
	return n
}

// writes returns the names of the changing requests, in order. The preview is a mutation by name only.
func (f *fake) writes() (ops []string) {
	defer f.lock()()
	for _, r := range f.requests {
		if strings.HasPrefix(r.query, "mutation") && r.op != "PreviewChangeSet" {
			ops = append(ops, r.op)
		}
	}
	return ops
}

// applied returns the variables of the last ApplyChangeSet request.
func (f *fake) applied() map[string]any {
	f.t.Helper()
	defer f.lock()()
	for _, r := range slices.Backward(f.requests) {
		if r.op == "ApplyChangeSet" {
			return r.vars
		}
	}
	f.t.Fatal("no change set was applied")
	return nil
}

// find returns the ID and configuration of a service in production.
func (f *fake) find(name string) (string, map[string]any) {
	for id, n := range f.services {
		if s := f.envs[prod].service(id); n == name && s != nil {
			return id, s
		}
	}
	return "", nil
}

func (f *fake) variable(app, name string) any {
	defer f.lock()()
	_, s := f.find(app)
	v, _ := s["variables"].(map[string]any)[name].(map[string]any)
	return v["value"]
}

func (f *fake) next(prefix string) string { f.seq++; return fmt.Sprintf("%s-%d", prefix, f.seq) }

func (f *fake) tick() time.Time { f.clock = f.clock.Add(10 * time.Millisecond); return f.clock }

type gone struct{} // the answer is lost

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Source: docs.railway.com/integrations/api#choosing-a-token-type.
	account := r.Header.Get("Authorization") == "Bearer "+accountToken
	project := r.Header.Get("Project-Access-Token") == projectTokenVal
	if r.Header.Get("Upgrade") != "" {
		f.serveStream(w, r, account || project)
		return
	}
	var req struct {
		OperationName string         `json:"operationName"`
		Query         string         `json:"query"`
		Variables     map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{op: req.OperationName, query: req.Query, vars: req.Variables})
	if after := f.throttle[req.OperationName]; len(after) > 0 {
		f.throttle[req.OperationName] = after[1:]
		f.mu.Unlock()
		w.Header().Set("Retry-After", after[0])
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	var data any
	msg := f.refuse[req.OperationName]
	if !account && !project || project && !tokenAllows(req.OperationName) {
		msg = "Not Authorized"
	}
	if msg == "" {
		env := f.envs[prod]
		if hook := f.before[req.OperationName]; hook != nil {
			delete(f.before, req.OperationName)
			hook(env)
		}
		data, msg = f.run(req.OperationName, req.Variables)
	}
	if msg != "" && f.echo {
		msg += " " + asJSON(req.Variables) + accountToken
	}
	lost := f.lose[req.OperationName] > 0
	if lost {
		f.lose[req.OperationName]--
	}
	var body []byte
	if msg != "" {
		// Source: docs.railway.com/integrations/api#errors; always HTTP 200.
		body = []byte(asJSON(map[string]any{"data": nil, "errors": []any{map[string]any{"message": msg, "extensions": map[string]any{"traceId": "trace-1"}}}}))
	} else {
		body = []byte(asJSON(map[string]any{"data": data}))
	}
	delay := f.delay
	f.mu.Unlock()
	if req.OperationName == "Deployment" {
		time.Sleep(delay)
	}
	if lost {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// tokenAllows models what a project token is refused: other environments' data, and releasing ownership, which "requires the ADMIN role" in the Schema.
func tokenAllows(op string) bool {
	return op != "Environments" && op != "Instances" && op != "ReleaseOwnership"
}

func edges[T any](nodes []T, out func(T) any) map[string]any {
	list := []any{}
	for _, n := range nodes {
		list = append(list, map[string]any{"node": out(n)})
	}
	return map[string]any{"edges": list}
}

func (f *fake) run(op string, vars map[string]any) (data any, msg string) {
	str := func(k string) string { s, _ := vars[k].(string); return s }
	env := f.envs[str("environment")]
	if env == nil && vars["environment"] != nil {
		return nil, "Environment not found"
	}
	switch op {
	case "ProjectToken":
		return map[string]any{"projectToken": map[string]any{"projectId": projectID, "environment": map[string]any{"id": prod, "name": "production"}}}, ""
	case "Environments":
		if str("project") != projectID {
			return nil, "Project not found"
		}
		return map[string]any{"project": map[string]any{"environments": edges([]*fakeEnv{f.envs[staging], f.envs[prod]}, func(e *fakeEnv) any { return map[string]any{"id": e.id, "name": e.name} })}}, ""
	case "Snapshot":
		f.poll(env)
		return map[string]any{
			"environment":              map[string]any{"id": env.id, "name": env.name, "projectId": projectID, "configEtag": env.tag(), "iacPartials": env.owners(), "config": f.visible(env)},
			"environmentStagedChanges": env.stagedPatch(),
			"project": map[string]any{"services": edges(slices.Sorted(maps.Keys(f.services)), func(id string) any {
				return map[string]any{"id": id, "name": f.services[id]}
			})},
		}, ""
	case "Guard":
		f.poll(env)
		return map[string]any{"environment": map[string]any{"configEtag": env.tag(), "iacPartials": env.owners()}, "environmentStagedChanges": env.stagedPatch()}, ""
	case "Service":
		var ds []*fakeDeployment
		for _, d := range slices.Backward(env.deployments) {
			if d.service == str("service") {
				ds = append(ds, d)
			}
		}
		// The order is deliberately not newest first: the Schema promises none.
		slices.SortFunc(ds, func(a, b *fakeDeployment) int { return strings.Compare(a.id, b.id) })
		return map[string]any{
			"deployments": edges(ds, func(d *fakeDeployment) any { return f.show(d) }),
			"domains":     map[string]any{"serviceDomains": append([]map[string]any{}, env.domains[str("service")]...), "customDomains": append([]map[string]any{}, env.domains["custom"]...)},
		}, ""
	case "Patches":
		patches := slices.Clone(env.patches)
		if !f.patchesUp {
			slices.Reverse(patches)
		}
		// Schema: QueryEnvironmentPatchesConnection, with a cursor that is only good for passing back.
		from := 0
		_, _ = fmt.Sscanf(str("after"), "cursor-%d", &from)
		to := len(patches)
		if first, ok := vars["first"].(float64); ok {
			to = min(to, from+int(first))
		} else {
			to = min(to, from+100)
		}
		page := edges(patches[from:to], func(p map[string]any) any { return p })
		page["pageInfo"] = map[string]any{"hasNextPage": to < len(patches), "endCursor": fmt.Sprint("cursor-", to)}
		return map[string]any{"environmentPatches": page}, ""
	case "Patch":
		for _, p := range env.patches {
			if p["id"] == str("id") {
				return map[string]any{"environmentPatch": p}, ""
			}
		}
		return nil, "Patch not found"
	case "Variables":
		out := map[string]any{"RAILWAY_ENVIRONMENT": env.name}
		for name, v := range env.service(str("service"))["variables"].(map[string]any) {
			value, _ := v.(map[string]any)["value"].(string)
			if to, ok := f.refs[value]; ok {
				value = to
			}
			out[name] = value
		}
		return map[string]any{"variables": out}, ""
	case "Instances":
		var in []string
		for _, id := range []string{prod, staging} {
			if f.envs[id].service(str("service")) != nil {
				in = append(in, id)
			}
		}
		return map[string]any{"service": map[string]any{"serviceInstances": edges(in, func(id string) any { return map[string]any{"environmentId": id} })}}, ""
	case "Deployment", "Failure", "Logs", "Steps", "CancelDeployment":
		d := f.deployment(str("id"))
		if d == nil {
			return nil, "Deployment not found"
		}
		if d.slow > 0 {
			if d.slow--; d.slow == 0 {
				d.instances = d.pending
			}
		}
		if op == "Deployment" && d.status == "SUCCESS" {
			if d.seenUp && f.fate != nil {
				f.fate(d)
			}
			d.seenUp = true
		}
		if op == "Logs" {
			since, _ := time.Parse(time.RFC3339Nano, str("since"))
			lines := []logEntry{}
			for _, l := range d.logs {
				if !l.Timestamp.Before(since) {
					lines = append(lines, l)
				}
			}
			return map[string]any{"deploymentLogs": lines}, ""
		}
		if op == "CancelDeployment" {
			close(d.stop)
			f.setStatus(d, "REMOVED") // Undecided: which status a cancelled deployment gets
			return map[string]any{"deploymentCancel": true}, ""
		}
		steps := edges(d.events, func(e map[string]any) any { return e })
		if op == "Steps" {
			return map[string]any{"deploymentEvents": steps, "deploymentLogs": append([]logEntry{}, d.logs...)}, ""
		}
		if op == "Failure" && d.eventError == "" {
			return map[string]any{"deployment": map[string]any{"diagnosis": nil}, "deploymentEvents": steps, "deploymentLogs": append([]logEntry{}, d.logs...)}, ""
		}
		if op == "Failure" {
			return map[string]any{
				"deployment": map[string]any{"diagnosis": f.echoed(f.envs[d.env], d, d.diagnosis)},
				"deploymentEvents": edges([]string{"", d.eventError}, func(e string) any {
					return map[string]any{"step": "HEALTHCHECK", "payload": map[string]any{"error": f.echoed(f.envs[d.env], d, e)}}
				}),
				"deploymentLogs": append([]logEntry{}, d.logs...),
			}, ""
		}
		return map[string]any{"deployment": f.show(d)}, ""
	case "PreviewChangeSet":
		set := vars["input"].(map[string]any)
		if msg := f.blocked(env, set); msg != "" {
			// Source: preview_diagnostics in the CLI's src/iac/engine.rs.
			return map[string]any{"environmentPreviewChangeSet": map[string]any{"changeSet": set, "diagnostics": []any{map[string]any{"severity": "error", "message": msg}}}}, ""
		}
		var left []any
		for _, c := range set["changes"].([]any) {
			if f.changes(env, c.(map[string]any)) {
				left = append(left, c)
			}
		}
		return map[string]any{"environmentPreviewChangeSet": map[string]any{"changeSet": map[string]any{"version": 1, "changes": left}, "diagnostics": []any{}}}, ""
	case "ApplyChangeSet":
		return f.apply(env, vars)
	case "ApplyStatus":
		if env.result == nil || env.result["id"] != str("id") {
			return nil, "Apply not found"
		}
		f.poll(env)
		return map[string]any{"environmentChangeSetApply": env.view()}, ""
	case "Deploy":
		if env.service(str("service")) == nil {
			return nil, "Service not found"
		}
		return map[string]any{"serviceInstanceDeployV2": f.deploy(env, str("service")).id}, ""
	case "DeleteService":
		id := str("service")
		if env.service(id) == nil {
			return nil, "Service not found"
		}
		delete(env.config["services"].(map[string]any), id)
		delete(env.domains, id)
		if !f.keepClaim {
			delete(env.partials, "service."+f.services[id])
		}
		// Schema: "the service itself is deleted once no instances remain in any environment".
		if f.envs[prod].service(id) == nil && f.envs[staging].service(id) == nil {
			delete(f.services, id)
		}
		env.etag++
		return map[string]any{"serviceDelete": true}, ""
	case "ReleaseOwnership":
		if vars["etag"] != env.tag() {
			return nil, "Environment changed"
		}
		for _, r := range vars["resources"].([]any) {
			if env.partials[r.(string)] == str("partial") {
				delete(env.partials, r.(string))
			}
		}
		env.etag++
		return map[string]any{"environmentIacPartialRelease": map[string]any{"affectedResources": vars["resources"]}}, ""
	case "CreateDomain":
		env.etag++
		d := map[string]any{"id": f.next("dom"), "domain": f.services[str("service")] + "-production.up.railway.app", "targetPort": vars["port"]}
		env.domains[str("service")] = append(env.domains[str("service")], d)
		return map[string]any{"serviceDomainCreate": d}, ""
	case "UpdateDomain":
		for _, d := range env.domains[str("service")] {
			if d["id"] == str("id") && d["domain"] == str("domain") {
				d["targetPort"] = vars["port"]
				env.etag++
				return map[string]any{"serviceDomainUpdate": true}, ""
			}
		}
		return nil, "Domain not found"
	}
	return nil, "unknown operation " + op
}

func (e *fakeEnv) tag() string { return fmt.Sprint("etag-", e.etag) }

// stagedPatch is an empty placeholder when nothing waits. Source: staged_patch_is_nonempty in the CLI's src/controllers/template_apply.rs.
func (e *fakeEnv) stagedPatch() map[string]any {
	if e.stagedState == "" && e.staged == nil {
		return map[string]any{"status": "STAGED", "patch": map[string]any{"services": map[string]any{}}}
	}
	state := e.stagedState
	if state == "" {
		state = "STAGED"
	}
	return map[string]any{"status": state, "patch": e.staged}
}

// visible hides what Railway hides: sealed values (docs.railway.com/variables#sealed-variables) and registry passwords (MASKED_CREDENTIAL_VALUE in the CLI).
func (f *fake) visible(env *fakeEnv) any {
	config := object(env.config)
	for _, s := range config["services"].(map[string]any) {
		s := s.(map[string]any)
		vars, _ := s["variables"].(map[string]any)
		for _, v := range vars {
			if v := v.(map[string]any); v["isSealed"] == true {
				v["value"] = ""
			}
		}
		if deploy, _ := s["deploy"].(map[string]any); deploy["registryCredentials"] != nil {
			deploy["registryCredentials"].(map[string]any)["password"] = "*****"
			if f.hidesLogin {
				deploy["registryCredentials"] = nil // Source: null_registry_credentials_do_not_churn in the CLI's src/iac/tests.rs
			}
		}
	}
	return config
}

// blocked is the ownership rule. Source: changes_blocked_by_ownership in the CLI's src/iac/partial.rs.
func (f *fake) blocked(env *fakeEnv, set map[string]any) string {
	for _, d := range set["declared"].([]any) {
		if owner := env.partials[d.(string)]; owner != "" && owner != set["partial"] {
			return d.(string) + " is owned by " + owner
		}
	}
	return ""
}

func (f *fake) named(env *fakeEnv, address string) (string, map[string]any) {
	for id, name := range f.services {
		if s := env.service(id); s != nil && "service."+name == address {
			return id, s
		}
	}
	return "", nil
}

// changes reports whether a change does anything. Source: preview_change_set in the CLI's src/iac/engine.rs, which says that the server compares with decrypted values.
func (f *fake) changes(env *fakeEnv, c map[string]any) bool {
	_, svc := f.named(env, c["address"].(string))
	if svc == nil {
		return true
	}
	vars, _ := svc["variables"].(map[string]any)
	switch c["kind"] {
	case "variable.set":
		v, _ := vars[c["variable"].(string)].(map[string]any)
		return v == nil || v["value"] != c["after"].(map[string]any)["value"] || f.previewKeeps && v["isSealed"] == true
	case "variable.delete":
		return vars[c["variable"].(string)] != nil
	}
	after := c["after"].(map[string]any)
	if f.previewKeeps && after["registryCredentials"] != nil {
		return true
	}
	field, _ := svc[c["field"].(string)].(map[string]any)
	merged := object(field)
	merge(merged, after)
	return asJSON(merged) != asJSON(field)
}

// merge is a sparse patch: null clears, and what is not named stays. Source: warn_omitted_values_left_in_place in the CLI's src/iac/change_set.rs.
func merge(into, from map[string]any) {
	for k, v := range from {
		if k == "type" {
			continue // the kind of source, which the stored configuration does not hold
		}
		if v == nil {
			delete(into, k)
			continue
		}
		if m, ok := v.(map[string]any); ok && k != "registryCredentials" {
			old, _ := into[k].(map[string]any)
			if old == nil {
				old = map[string]any{}
			}
			merge(old, m)
			v = old
		}
		into[k] = v
	}
}

// onlyOne keeps the first or the last of several updates of one block.
func onlyOne(changes []any, which string) []any {
	same := func(a, b any) bool {
		x, y := a.(map[string]any), b.(map[string]any)
		return x["field"] != nil && x["field"] == y["field"]
	}
	var out []any
	for _, c := range changes {
		i := slices.IndexFunc(out, func(o any) bool { return same(o, c) })
		switch {
		case i < 0:
			out = append(out, c)
		case which == "last":
			out[i] = c
		}
	}
	return out
}

func (f *fake) apply(env *fakeEnv, vars map[string]any) (any, string) {
	set := vars["input"].(map[string]any)
	// Schema: "the apply is rejected if the environment has changed since". The wording of the error is not documented.
	if vars["etag"] != env.tag() {
		return nil, "Environment config changed since it was read"
	}
	if msg := f.blocked(env, set); msg != "" {
		return nil, msg
	}
	if f.oneUpdate != "" {
		set["changes"] = onlyOne(set["changes"].([]any), f.oneUpdate)
	}
	touched := map[string]any{}
	var results []any
	starts := false
	service := ""
	created := false
	for i, c := range set["changes"].([]any) {
		c := c.(map[string]any)
		result := map[string]any{"kind": c["kind"], "path": c["path"], "status": "applied"}
		if f.applyLimit > 0 && i >= f.applyLimit {
			result["status"] = "failed"
			results = append(results, result)
			continue
		}
		results = append(results, result)
		id, svc := f.named(env, c["address"].(string))
		key := id
		if c["kind"] == "resource.create" {
			r := c["resource"].(map[string]any)
			id, svc = f.create(env, r)
			// Seen on Railway itself: a new service gets one replica in the default region, whatever numReplicas asks for, and the region's number is the one that counts.
			if object(r["deploy"])["multiRegionConfig"] == nil {
				svc["deploy"].(map[string]any)["multiRegionConfig"] = map[string]any{"us-west2": map[string]any{"numReplicas": 1.0}}
			}
			created = true
			key = f.services[id] // Source: graph_to_environment_config in the CLI's src/iac/compiler.rs keys a new service by name
		}
		service = id
		part, _ := touched[key].(map[string]any)
		if part == nil {
			part = map[string]any{}
			touched[key] = part
		}
		switch c["kind"] {
		case "resource.create":
			part["source"], starts = svc["source"], true
		case "resource.update":
			field := c["field"].(string)
			after := object(c["after"])
			part[field] = after
			starts = starts || f.slowReplicas == 0 || field != "deploy" || slices.ContainsFunc(slices.Collect(maps.Keys(after)), func(k string) bool { return k != "numReplicas" && k != "multiRegionConfig" })
			f.update(env, id, svc, field, after)
		case "variable.set":
			name := c["variable"].(string)
			v, _ := svc["variables"].(map[string]any)[name].(map[string]any)
			if v == nil {
				v = map[string]any{}
			}
			v["value"] = c["after"].(map[string]any)["value"]
			svc["variables"].(map[string]any)[name] = v
			part["variables"], starts = map[string]any{name: v}, true
		case "variable.delete":
			name := c["variable"].(string)
			delete(svc["variables"].(map[string]any), name)
			part["variables"], starts = map[string]any{name: nil}, true
		}
	}
	// Source: the note above apply_change_set in the CLI's src/iac/engine.rs, that an apply merges into the staged patch.
	if env.staged != nil {
		for id, s := range env.staged["services"].(map[string]any) {
			touched[id] = s
			merge(env.service(id), s.(map[string]any))
		}
		env.staged = nil
	}
	env.unclaimed, env.lag = maps.Clone(env.partials), f.claimLag
	if !f.noClaim {
		for _, d := range set["declared"].([]any) {
			env.partials[d.(string)] = set["partial"].(string)
		}
	}
	env.etag++
	patch := map[string]any{"id": f.next("patch"), "status": "COMMITTED", "message": vars["message"], "createdAt": f.tick(), "appliedAt": f.tick(), "patch": map[string]any{"services": touched}}
	env.patches = append(env.patches, patch)

	status := "applied"
	diagnostics := []any{}
	if f.applyLimit > 0 {
		status = "partially_applied"
		diagnostics = append(diagnostics, map[string]any{"severity": "error", "message": "volume quota reached" + f.echoed(env, nil, "")})
	}
	if f.applyStatus != "" {
		status = f.applyStatus
	}
	deployment := any(nil)
	if starts && !f.noDeployment && f.applyStatus == "" && service != "" {
		deployment = f.deploy(env, service).id
	}
	if created && f.leaky {
		other := f.envs[staging]
		other.config["services"].(map[string]any)[service] = object(env.service(service))
	}
	f.applyLimit = 0 // one bad day
	env.result = map[string]any{"id": f.next("apply"), "status": status, "stagedPatchId": patch["id"], "deploymentId": deployment, "diagnostics": diagnostics, "changes": results}
	env.polls, env.stagedState = 2, "APPLYING" // Schema: EnvironmentPatchStatus
	return map[string]any{"environmentApplyChangeSet": env.view()}, ""
}

// view shows an apply as running until it was asked about often enough. Source: wait_for_apply in the CLI's src/iac/engine.rs.
func (e *fakeEnv) view() map[string]any {
	if e.polls == 0 {
		return e.result
	}
	out := maps.Clone(e.result)
	out["status"], out["changes"] = "applying", []any{}
	return out
}

func (f *fake) poll(env *fakeEnv) {
	if env.polls > 0 {
		env.polls--
	}
	if env.stagedState == "APPLYING" {
		if env.polls == 0 {
			env.stagedState = ""
		}
	}
}

func (f *fake) create(env *fakeEnv, r map[string]any) (string, map[string]any) {
	id := ""
	for have, name := range f.services {
		if name == r["name"] {
			id = have // Undecided: whether a name known in another environment is the same service
		}
	}
	if id == "" {
		id = f.next("svc")
		f.services[id] = r["name"].(string)
	}
	svc := map[string]any{"source": map[string]any{"image": r["source"].(map[string]any)["image"]}, "variables": map[string]any{}, "deploy": map[string]any{}}
	env.config["services"].(map[string]any)[id] = svc
	vars, _ := r["variables"].(map[string]any)
	for name, v := range vars {
		svc["variables"].(map[string]any)[name] = map[string]any{"value": v.(map[string]any)["value"]}
	}
	deploy, _ := r["deploy"].(map[string]any)
	f.update(env, id, svc, "deploy", deploy)
	return id, svc
}

// update applies one block. environment.schema.json has no numReplicas of its own, so the short form the CLI sends ends up in multiRegionConfig.
func (f *fake) update(env *fakeEnv, id string, svc map[string]any, field string, after map[string]any) {
	block, _ := svc[field].(map[string]any)
	if block == nil {
		block = map[string]any{}
		svc[field] = block
	}
	// Source: diff_top_level_field in the CLI's src/iac/change_set.rs names only the image when a service leaves its repository, so the kind of source decides.
	if field == "source" && after["type"] == "image" {
		delete(block, "repo")
	}
	n, short := after["numReplicas"]
	delete(after, "numReplicas")
	merge(block, after)
	if field != "deploy" {
		return
	}
	if regions, _ := block["multiRegionConfig"].(map[string]any); len(regions) == 0 || short {
		if n == nil {
			n = 1.0
		}
		block["multiRegionConfig"] = map[string]any{"us-west2": map[string]any{"numReplicas": n}}
	}
	if f.slowReplicas == 0 {
		return
	}
	want := f.placed(svc)
	for _, d := range env.deployments {
		if d.service == id && d.status == "SUCCESS" && !slices.Equal(d.instances, want) {
			// Source: "removed replicas are drained gracefully", docs.railway.com/deployments/scaling. Until then the old ones run.
			d.pending, d.slow = want, f.slowReplicas
		}
	}
}

// placed returns the running replicas a configuration asks for.
func (f *fake) placed(svc map[string]any) (out []fakeInstance) {
	regions, _ := svc["deploy"].(map[string]any)["multiRegionConfig"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(regions)) {
		n := object(regions[name])["numReplicas"].(float64)
		out = append(out, slices.Repeat([]fakeInstance{{"RUNNING", name}}, int(n))...)
	}
	return out
}

// deploy starts a deployment that goes through f.script by itself.
func (f *fake) deploy(env *fakeEnv, service string) *fakeDeployment {
	svc := env.service(service)
	d := &fakeDeployment{id: f.next("dep"), service: service, env: env.id, image: svc["source"].(map[string]any)["image"].(string), created: f.tick(), stop: make(chan struct{})}
	env.deployments = append(env.deployments, d)
	script := slices.Clone(f.script)
	f.setStatus(d, script[0])
	command, _ := object(svc["deploy"])["preDeployCommand"].([]any)
	go func() {
		// Source: production_argv and predeploy_step_key in the CLI's src/commands/stack_engine: it runs for every new deployment, with the new image, in a container of its own.
		if len(command) > 0 && !f.release(d, command[0].(string)) {
			return
		}
		for _, status := range script[1:] {
			time.Sleep(2 * time.Millisecond)
			f.mu.Lock()
			f.setStatus(d, status)
			f.mu.Unlock()
		}
	}()
	return d
}

// release runs the pre-deploy command of a deployment and reports whether the deployment goes on. A command that begins with "fail" fails, "hang" runs until the deployment is cancelled, and any other succeeds.
func (f *fake) release(d *fakeDeployment, command string) bool {
	step := func(change map[string]any) {
		e := map[string]any{"step": stepRelease, "createdAt": f.tick(), "completedAt": nil, "payload": nil}
		if len(d.events) > 0 {
			e = maps.Clone(d.events[0])
		}
		maps.Copy(e, change)
		if d.events = []map[string]any{e}; f.noEvents {
			d.events = nil
			return
		}
		f.publish("WatchEvents", d.id, map[string]any{"deploymentEvents": e})
	}
	f.mu.Lock()
	f.commands = append(f.commands, d.image+": "+command)
	f.setStatus(d, "DEPLOYING")
	step(nil)
	f.write(d.id, "one table changed"+f.echoed(f.envs[d.env], d, ""))
	f.mu.Unlock()
	if strings.HasPrefix(command, "hang") {
		<-d.stop
		return false
	}
	time.Sleep(5 * time.Millisecond)
	defer f.lock()()
	if !strings.HasPrefix(command, "fail") {
		step(map[string]any{"completedAt": f.tick()})
		f.write(d.id, "the app has started")
		return true
	}
	step(map[string]any{"completedAt": f.tick(), "payload": map[string]any{"error": "Pre-deploy command failed with exit code 3"}})
	d.status = "FAILED"
	f.publish("WatchDeployment", d.id, map[string]any{"deployment": f.show(d)})
	return false
}

// setStatus moves a deployment on. When one succeeds, the one before it is removed: docs.railway.com/deployments/reference#deployment-states.
func (f *fake) setStatus(d *fakeDeployment, status string) {
	env := f.envs[d.env]
	d.status, d.since = status, time.Now()
	switch status {
	case "SUCCESS":
		if svc := env.service(d.service); svc != nil {
			d.instances = f.placed(svc)
		}
		for _, old := range env.deployments {
			if old != d && old.service == d.service && old.created.Before(d.created) && old.status == "SUCCESS" {
				f.setStatus(old, "REMOVED")
			}
		}
	case "REMOVED":
		d.instances = nil
	case "FAILED", "CRASHED":
		d.diagnosis = "The healthcheck path / never answered"
		d.eventError = "Healthcheck failed after 5 attempts"
		d.logs = append(d.logs, logEntry{Timestamp: f.tick(), Message: "panic: no database" + f.echoed(env, d, "")})
	}
	f.publish("WatchDeployment", d.id, map[string]any{"deployment": f.show(d)})
}

// echoed adds every value of a service to a text, as an app that prints its environment would.
func (f *fake) echoed(env *fakeEnv, d *fakeDeployment, text string) string {
	if !f.echo {
		return text
	}
	for id := range env.config["services"].(map[string]any) {
		if f.services[id] == "other" || d != nil && d.service != id {
			continue
		}
		vars, _ := env.service(id)["variables"].(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(vars)) {
			value, _ := vars[name].(map[string]any)["value"].(string)
			if to, ok := f.refs[value]; ok {
				value = to
			}
			text += " " + name + "=" + value
		}
	}
	return text
}

func (f *fake) deployment(id string) *fakeDeployment {
	for _, e := range f.envs {
		for _, d := range e.deployments {
			if d.id == id {
				return d
			}
		}
	}
	return nil
}

func (f *fake) show(d *fakeDeployment) map[string]any {
	instances := []any{}
	for i, s := range d.instances {
		region := any(s.region)
		if f.noRegions {
			region = nil
		}
		instances = append(instances, map[string]any{"id": fmt.Sprint(d.id, "-", i), "status": s.status, "region": region})
	}
	meta := map[string]any{"image": d.image}
	if f.noImage {
		meta = map[string]any{"reason": "deploy"}
	}
	return map[string]any{"id": d.id, "status": d.status, "createdAt": d.created, "statusUpdatedAt": d.since, "serviceId": d.service, "environmentId": d.env, "deploymentStopped": d.stopped(), "meta": meta, "instances": instances}
}

// stopped is what Railway itself says, seen in December 2026: true for everything that does not run, a deployment that is only starting included.
func (d *fakeDeployment) stopped() bool {
	over := func(i fakeInstance) bool { return i.status == "CRASHED" || i.status == "EXITED" }
	return d.status != "SUCCESS" && d.status != "SLEEPING" || len(d.instances) > 0 && !slices.ContainsFunc(d.instances, func(i fakeInstance) bool { return !over(i) })
}

// print adds a log line to a deployment and streams it.
func (f *fake) print(id, text string) {
	defer f.lock()()
	f.write(id, text)
}

func (f *fake) write(id, text string) {
	d := f.deployment(id)
	line := logEntry{Timestamp: f.tick(), Message: text}
	line.Tags = &struct {
		Instance string `json:"deploymentInstanceId"`
	}{id + "-0"}
	d.logs = append(d.logs, line)
	f.publish("WatchLogs", id, map[string]any{"deploymentLogs": []logEntry{line}})
}

// fakeConn is one graphql-transport-ws connection. Source: PROTOCOL.md of enisdenjo/graphql-ws, and src/subscription.rs in the CLI.
type fakeConn struct {
	conn *websocket.Conn
	subs map[string][2]string // subscription ID to operation and deployment
	send chan wsMessage
}

func (f *fake) serveStream(w http.ResponseWriter, r *http.Request, allowed bool) {
	f.mu.Lock()
	off := f.noStreams
	f.mu.Unlock()
	if off || !allowed {
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"graphql-transport-ws"}})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	if conn.Subprotocol() != "graphql-transport-ws" {
		f.t.Error("the stream does not ask for graphql-transport-ws")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &fakeConn{conn: conn, subs: map[string][2]string{}, send: make(chan wsMessage, 1000)}
	f.mu.Lock()
	f.conns[c] = true
	f.mu.Unlock()
	defer func() {
		defer f.lock()()
		delete(f.conns, c)
	}()
	go func() {
		for {
			select {
			case m := <-c.send:
				if wsjson.Write(ctx, conn, m) != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	ponged := false
	for {
		var m wsMessage
		if wsjson.Read(ctx, conn, &m) != nil {
			return
		}
		switch m.Type {
		case "connection_init":
			c.send <- wsMessage{Type: "ping"} // a client that does not answer this one is cut off
			c.send <- wsMessage{Type: "connection_ack"}
		case "pong":
			ponged = true
		case "subscribe":
			if !ponged {
				f.t.Error("the client did not answer the protocol's ping")
			}
			var p struct {
				OperationName string         `json:"operationName"`
				Query         string         `json:"query"`
				Variables     map[string]any `json:"variables"`
			}
			_ = json.Unmarshal(m.Payload, &p)
			f.subscribed(c, m.ID, fakeRequest{op: p.OperationName, query: p.Query, vars: p.Variables})
		}
	}
}

func (f *fake) subscribed(c *fakeConn, id string, r fakeRequest) {
	defer f.lock()()
	f.requests = append(f.requests, r)
	if msg := f.refuse[r.op]; msg != "" {
		c.send <- wsMessage{ID: id, Type: "error", Payload: json.RawMessage(asJSON([]any{map[string]any{"message": msg}}))}
		return
	}
	d := f.deployment(r.vars["id"].(string))
	c.subs[id] = [2]string{r.op, d.id}
	if f.pushNothing {
		return
	}
	data := map[string]any{"deployment": f.show(d)}
	if r.op == "WatchEvents" {
		if len(d.events) == 0 {
			return
		}
		data = map[string]any{"deploymentEvents": d.events[0]}
	}
	if r.op == "WatchLogs" {
		data = map[string]any{"deploymentLogs": append([]logEntry{}, d.logs...)}
	}
	c.send <- wsMessage{ID: id, Type: "next", Payload: json.RawMessage(asJSON(map[string]any{"data": data}))}
}

func (f *fake) publish(op, id string, data any) {
	payload := json.RawMessage(asJSON(map[string]any{"data": data}))
	for c := range f.conns {
		for sub, want := range c.subs {
			if want == [2]string{op, id} {
				c.send <- wsMessage{ID: sub, Type: "next", Payload: payload}
			}
		}
	}
}

func (f *fake) dropStreams() {
	f.mu.Lock()
	var all []*fakeConn
	for c := range f.conns {
		all = append(all, c)
	}
	f.mu.Unlock()
	for _, c := range all {
		c.conn.CloseNow()
	}
}

// printWhileDown cuts every stream and prints a line nobody is listening to.
func (f *fake) printWhileDown(id, text string) {
	f.mu.Lock()
	for c := range f.conns {
		clear(c.subs)
	}
	f.write(id, text)
	f.mu.Unlock()
	f.dropStreams()
}

func (f *fake) streams() int { defer f.lock()(); return len(f.conns) }

// eventually polls until ok, instead of sleeping for a guess.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}
