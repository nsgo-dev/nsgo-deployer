package fly

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

// The fake below stands in for api.machines.dev, api.fly.io's log endpoint and the image registries. Nothing here was checked against the real Fly. Each behaviour names its source:
//
//	[spec]  Fly's OpenAPI document, https://docs.machines.dev/spec/openapi3.json
//	[docs]  a page of https://docs.fly.io, named by its path
//	[go]    github.com/superfly/fly-go v0.12.24
//	[ctl]   github.com/superfly/flyctl
//	[live]  seen on Fly itself, in December 2026
//	[open]  no source settles it; a field of quirks selects the answer, and the main tests run with each
//	[made]  invented so that the fake can run at all, such as how many seconds a boot takes; no test should depend on it
type quirks struct {
	duplicateNames bool // two Machines may get one name. [spec] only says uniqueness is "enforced on a best-effort basis".
	saltedDigests  bool // writing an equal secret value gives a new digest. [spec] calls it "digest of the value" and no more.
	staleChecks    bool // after an update the old version's check results stay until the first new one, and updated_at moves only when the status does
	pendingChecks  bool // a check that has not run yet is listed as critical, not left out
	metaVersions   bool // PATCH metadata makes a new version. [ctl] says it edits the current one.
	noOldDigest    bool // GET ?version= leaves image_ref.digest empty
	normalised     bool // configs come back in fly-go's spelling with empty fields added, instead of [spec] "as provided"
	staleReads     bool // for a second after a write, reads still answer from before it. [go] waits out such a lag for apps; nothing is said about Machines.
	repeatedLogs   bool // a log page starts with the last line of the page before
	refusal        int  // the status for a taken Machine name and for an image that cannot be pulled; 0 means 400
}

// awkward is the less convenient answer to every open question.
var awkward = quirks{duplicateNames: true, saltedDigests: true, staleChecks: true, pendingChecks: true, metaVersions: true, noOldDigest: true, normalised: true, staleReads: true, repeatedLogs: true, refusal: http.StatusUnprocessableEntity}

const (
	testToken  = "FlyV1 fm2_TOKENTOKENTOKEN"
	otherToken = "FlyV1 fm2_OTHEROTHEROTHER"
)

type fake struct {
	t *testing.T
	quirks
	transport http.RoundTripper

	mu        sync.Mutex
	apps      map[string]*fakeApp
	keys      map[string]string // idempotency key to app name
	registry  map[string]string // "repository:tag" or "repository@digest" to digest
	behaviour map[string]string // image reference to what its container does
	buckets   map[string]*bucket
	entries   []logEntry
	serial    int
	throttles int
	commands  []ranCommand
	logDelay  time.Duration // how long a line takes until it can be read
	// answer, if set, can replace the answer to a request: with after unset the request is not carried out.
	answer func(pattern string, r *http.Request) (err *apiError, after bool)
}

type fakeApp struct {
	name, org string
	created   time.Time
	deleted   time.Time
	machines  []*fakeMachine
	secrets   map[string]fakeSecret
	history   []secretsVersion
	ips       []map[string]any
	volumes   []map[string]any
	certs     []string
}

type fakeSecret struct{ value, digest string }

type secretsVersion struct {
	at     time.Time
	values map[string]fakeSecret
}

type fakeMachine struct {
	id, name, region, state, host string
	created, updated              time.Time
	started                       time.Time
	config                        map[string]any
	version                       string
	versions                      []fakeVersion // oldest first
	events                        []map[string]any
	oldChecks                     []map[string]any
	labelled                      time.Time // when the metadata was last patched
	lease                         *fakeLease
	sees                          map[string]string // the environment of the running container
	boots                         int               // how often the container was started
	restarts                      int
	minSecrets                    int
	before                        map[string]any // how it looked before the last write

	next  time.Time // when then runs
	then  func()
	clock time.Time // the time of the transition being made up for, or zero
}

type fakeVersion struct {
	id     string
	config map[string]any
	digest string
}

type fakeLease struct {
	nonce, owner, description string
	expires                   time.Time
}

// ranCommand is what the fake wrote down when it started a Machine for a release command.
type ranCommand struct {
	image  string
	config map[string]any
	sees   map[string]string
	beside []string // the other Machines, as "name image state"
}

type logEntry struct {
	app, instance, text string
	at                  time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// inFake runs a test in a bubble with virtual time, so waiting for health or for a lease to run out costs nothing.
func inFake(t *testing.T, q quirks, test func(t *testing.T, f *fake)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		f := &fake{
			t: t, quirks: q, apps: map[string]*fakeApp{}, keys: map[string]string{}, registry: map[string]string{},
			behaviour: map[string]string{}, buckets: map[string]*bucket{},
		}
		srv := httptest.NewTestServer(t, f.handler())
		f.transport = srv.Client().Transport
		for _, tag := range []string{"v1", "v2", "v3"} {
			f.push("example/web:"+tag, "ok")
		}
		test(t, f)
	})
}

// inBoth runs a test with the documented or convenient answers and again with the awkward ones.
func inBoth(t *testing.T, test func(t *testing.T, f *fake)) {
	t.Parallel()
	for name, q := range map[string]quirks{"plain": {}, "awkward": awkward} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inFake(t, q, test)
		})
	}
}

// push puts an image into the registry. behaviour is what its container does: "ok", "sick" (fails its health check), "crash" (exits with 1 after a second), "late" (exits with 1 after three seconds), "once" (exits with 0 after a second) or "mute" (its check never reports).
func (f *fake) push(ref, behaviour string) (digest string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serial++
	sum := sha256.Sum256([]byte(ref + strconv.Itoa(f.serial)))
	digest = "sha256:" + hex.EncodeToString(sum[:])
	repo, _, _ := strings.Cut(ref, ":")
	f.registry[ref], f.registry[repo+"@"+digest] = digest, digest
	f.behaviour[digest] = behaviour
	return digest
}

// purge removes an image, as Fly may do with one no Machine uses. [docs] blueprints/using-the-fly-docker-registry
func (f *fake) purge(ref string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	digest := f.registry[ref]
	maps.DeleteFunc(f.registry, func(_, d string) bool { return d == digest })
}

// app returns the live app, or nil.
func (f *fake) app(name string) *fakeApp {
	a := f.apps[name]
	if a == nil || !a.deleted.IsZero() && !time.Now().Before(a.deleted) {
		return nil
	}
	return a
}

func (a *fakeApp) live() (out []*fakeMachine) {
	for _, m := range a.machines {
		m.settle()
		if m.state != "destroyed" {
			out = append(out, m)
		}
	}
	return out
}

func (m *fakeMachine) after(d time.Duration, then func()) { m.next, m.then = m.now().Add(d), then }

func (m *fakeMachine) now() time.Time {
	if m.clock.IsZero() {
		return time.Now()
	}
	return m.clock
}

// settle makes the transitions that are due, each at its own time.
func (m *fakeMachine) settle() {
	for m.then != nil && !time.Now().Before(m.next) {
		then := m.then
		m.then, m.clock = nil, m.next
		then()
	}
	m.clock = time.Time{}
}

type apiError struct {
	code int
	body map[string]any
}

func fail(code int, format string, args ...any) *apiError {
	return &apiError{code, map[string]any{"error": fmt.Sprintf(format, args...)}}
}

type handler func(r *http.Request, in map[string]any) (code int, out any, err *apiError)

// lag is how long a new app or a new secrets version is unknown to API servers other than the one that wrote it. That they lag is behind [go] flaps/affinity.go and [spec] min_version; the time is [made].
const lag = 8 * time.Second

func (f *fake) handler() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern string, h handler) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" api.machines.dev/v1"+path, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.serve(w, r, pattern, h)
		})
	}
	api("POST /apps", f.createApp)
	api("GET /apps", f.listApps)
	api("GET /apps/{app}", f.getApp)
	api("DELETE /apps/{app}", f.deleteApp)
	api("GET /apps/{app}/machines", f.listMachines)
	api("POST /apps/{app}/machines", f.createMachine)
	api("GET /apps/{app}/machines/{id}", f.getMachine)
	api("POST /apps/{app}/machines/{id}", f.updateMachine)
	api("DELETE /apps/{app}/machines/{id}", f.deleteMachine)
	api("POST /apps/{app}/machines/{id}/start", f.startMachine)
	api("POST /apps/{app}/machines/{id}/stop", f.stopMachine)
	api("GET /apps/{app}/machines/{id}/versions", f.listVersions)
	api("PATCH /apps/{app}/machines/{id}/metadata", f.patchMetadata)
	api("GET /apps/{app}/machines/{id}/lease", f.getLease)
	api("POST /apps/{app}/machines/{id}/lease", f.createLease)
	api("DELETE /apps/{app}/machines/{id}/lease", f.deleteLease)
	api("GET /apps/{app}/secrets", f.listSecrets)
	api("POST /apps/{app}/secrets", f.writeSecrets)
	api("GET /apps/{app}/ip_assignments", f.listIPs)
	api("POST /apps/{app}/ip_assignments", f.assignIP)
	api("GET /apps/{app}/volumes", f.listVolumes)
	api("GET /apps/{app}/certificates", f.listCertificates)
	mux.HandleFunc("GET api.fly.io/api/v1/apps/{app}/logs", f.logs)
	for _, host := range []string{"registry.fly.io", "index.docker.io"} {
		mux.HandleFunc(host+"/v2/", f.serveRegistry)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.t.Errorf("unexpected request: %s %s%s", r.Method, r.Host, r.URL)
		w.WriteHeader(http.StatusNotImplemented)
	})
	return mux
}

func send(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request, pattern string, h handler) {
	// [docs] machines/api/working-with-machines-api: 1 request a second per action and Machine or app with a burst of 3, for Get Machine 5 with a burst of 10. The body is from [go] flaps_apps_test.go.
	rate, burst := 1.0, 3.0
	if pattern == "GET /apps/{app}/machines/{id}" {
		rate, burst = 5, 10
	}
	key := pattern + " " + r.PathValue("app") + " " + r.PathValue("id")
	b := f.buckets[key]
	if b == nil {
		b = &bucket{burst, time.Now()}
		f.buckets[key] = b
	}
	b.tokens, b.at = min(burst, b.tokens+rate*time.Since(b.at).Seconds()), time.Now()
	if b.tokens < 1 {
		f.throttles++
		send(w, http.StatusTooManyRequests, map[string]any{"error": "rate limit exceeded"})
		return
	}
	b.tokens--

	auth := r.Header.Get("Authorization")
	if auth != testToken && auth != otherToken && auth != "Bearer "+testToken && auth != "Bearer "+otherToken {
		send(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if name := r.PathValue("app"); name != "" {
		a := f.app(name)
		// [go] flaps/affinity.go: right after an app is created only the API server named by the affinity token knows it.
		if a == nil || time.Since(a.created) < lag && r.Header.Get("Fly-Flaps-Affinity") == "" {
			send(w, http.StatusNotFound, map[string]any{"error": "app not found"}) // [go] flaps_apps_test.go
			return
		}
		// [go] AppNameAvailable: a name held by an organization the token cannot read answers 403.
		if (a.org == "other-org") != (strings.HasSuffix(auth, otherToken)) {
			send(w, http.StatusForbidden, map[string]any{"error": "app is not accessible with this token"})
			return
		}
		for _, m := range a.machines {
			m.settle()
		}
	}
	var in map[string]any
	if body, _ := io.ReadAll(r.Body); len(body) > 0 {
		if err := json.Unmarshal(body, &in); err != nil {
			send(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	var replaced *apiError
	after := false
	if f.answer != nil {
		replaced, after = f.answer(pattern, r)
	}
	code, out, err := 0, any(nil), replaced
	if replaced == nil || after {
		code, out, err = h(r, in)
	}
	if replaced != nil {
		err = replaced
	}
	if err != nil {
		send(w, err.code, err.body)
		return
	}
	if name := cmp.Or(r.PathValue("app"), str(in["name"])); strings.HasPrefix(pattern, "POST /apps") || pattern == "GET /apps/{app}" {
		claims, _ := json.Marshal(map[string]any{"app_name": name, "instance_id": "i1", "expires_at": time.Now().Add(time.Minute)})
		w.Header().Set("Fly-Flaps-Affinity", base64.RawURLEncoding.EncodeToString(claims)+".signature")
	}
	send(w, code, out)
}

func str(v any) string { s, _ := v.(string); return s }

func num(v any) int { n, _ := v.(float64); return int(n) }

// ulid returns an ID that sorts by time, like the ones Fly uses for versions and events ([spec] "26-character Machine version ID", MachineEvent.id "a ULID").
func (f *fake) ulid() string {
	f.serial++
	return fmt.Sprintf("01%014X%010X", time.Now().UnixMilli(), f.serial)
}

func (f *fake) createApp(_ *http.Request, in map[string]any) (int, any, *apiError) {
	name, key := str(in["name"]), str(in["idempotency_key"])
	// [spec] idempotency_key: a repeated request returns the app the first one made; the key cannot be used for another name.
	if first := f.keys[key]; key != "" && first != "" {
		if first != name {
			return 0, nil, fail(http.StatusUnprocessableEntity, "idempotency key was already used")
		}
		return http.StatusCreated, f.showApp(f.apps[name]), nil
	}
	if f.app(name) != nil {
		// [spec] POST /v1/apps 422: "status is name_taken when the app name is already in use". The text is [go] legacyNameTakenMessage.
		return 0, nil, &apiError{http.StatusUnprocessableEntity, map[string]any{"error": "Validation failed: Name has already been taken", "status": "name_taken"}}
	}
	f.keys[key] = name
	f.apps[name] = &fakeApp{name: name, org: str(in["org_slug"]), created: time.Now(), secrets: map[string]fakeSecret{}}
	return http.StatusCreated, f.showApp(f.apps[name]), nil
}

func (f *fake) showApp(a *fakeApp) map[string]any {
	return map[string]any{
		"id": a.name, "name": a.name, "status": "deployed", "machine_count": len(a.live()), "volume_count": len(a.volumes),
		"organization": map[string]any{"name": a.org, "slug": a.org},
	}
}

func (f *fake) listApps(r *http.Request, _ map[string]any) (int, any, *apiError) {
	org := r.URL.Query().Get("org_slug")
	var out []any
	for _, name := range sortedKeys(f.apps) {
		if a := f.app(name); a != nil && (a.org == org || org == "personal" && a.org == "evan-123") {
			out = append(out, f.showApp(a))
		}
	}
	return http.StatusOK, map[string]any{"apps": out, "total_apps": len(out)}, nil
}

func (f *fake) getApp(r *http.Request, _ map[string]any) (int, any, *apiError) {
	return http.StatusOK, f.showApp(f.app(r.PathValue("app"))), nil
}

func (f *fake) deleteApp(r *http.Request, _ map[string]any) (int, any, *apiError) {
	a := f.app(r.PathValue("app"))
	for _, m := range a.live() {
		// [open] whether a lease protects its app; the fake says yes, so that the code has to cope.
		if err := m.locked(r); err != nil {
			return 0, nil, err
		}
		// [docs] machines/api/apps-resource: stop the Machines first or send force=true. The status is [made].
		if m.state != "stopped" && r.URL.Query().Get("force") != "true" {
			return 0, nil, fail(http.StatusPreconditionFailed, "app has running Machines")
		}
	}
	if a.deleted.IsZero() {
		a.deleted = time.Now().Add(3 * time.Second)
	}
	return http.StatusAccepted, nil, nil // [spec] 202
}

func (f *fake) listMachines(r *http.Request, _ map[string]any) (int, any, *apiError) {
	out := []any{} // [spec] destroyed Machines only with include_deleted
	for _, m := range f.app(r.PathValue("app")).live() {
		if now := f.read(m); now != nil {
			out = append(out, now)
		}
	}
	return http.StatusOK, out, nil
}

// read is what a list or get shows, which can be out of date. nil means the Machine is not known yet.
func (f *fake) read(m *fakeMachine) map[string]any {
	if f.staleReads && time.Since(m.updated) < time.Second {
		return m.before
	}
	return f.showMachine(m, m.config, f.digest(m.config))
}

func (f *fake) digest(cfg map[string]any) string {
	image := str(cfg["image"])
	if _, digest, ok := strings.Cut(image, "@"); ok {
		return digest
	}
	return f.registry[image]
}

func (f *fake) showMachine(m *fakeMachine, cfg map[string]any, digest string) map[string]any {
	out := map[string]any{
		"id": m.id, "name": m.name, "region": m.region, "state": m.state, "instance_id": m.version, "version": m.version,
		"created_at": m.created.Format(time.RFC3339Nano), "updated_at": m.updated.Format(time.RFC3339Nano),
		"host_status": cmp.Or(m.host, "ok"), "events": m.events, "checks": f.checks(m), "config": f.showConfig(cfg),
		"image_ref": map[string]any{"digest": m.versions[len(m.versions)-1].digest},
	}
	if digest != "" {
		out["image_ref"] = map[string]any{"digest": digest}
	}
	if m.host != "" {
		// [spec] Machine.config is null while the host is not reachable; incomplete_config has what is known.
		out["config"], out["incomplete_config"] = nil, cfg
	}
	return out
}

// showConfig returns the config "as provided when it was created or last updated" [spec]. With normalised it is what fly-go's own types would print, in case Fly passes configs through them: [go] machine_types.go has init, force_instance_key and autostop without omitempty or with a marshaller of their own.
func (f *fake) showConfig(cfg map[string]any) map[string]any {
	out, _ := clone(cfg)
	for _, m := range objects(out["mounts"]) {
		if m["volume"] != nil {
			m["name"], m["encrypted"], m["size_gb"] = "data", true, 1. // [live]
		}
	}
	if !f.normalised {
		return out
	}
	if out["init"] == nil {
		out["init"] = map[string]any{}
	}
	for _, s := range objects(out["services"]) {
		s["force_instance_key"] = nil
		if s["autostop"] == "off" {
			s["autostop"] = false
		}
	}
	for _, c := range checks(out) {
		c["headers"] = []any{}
	}
	return out
}

func (f *fake) find(r *http.Request) (*fakeApp, *fakeMachine, *apiError) {
	a := f.app(r.PathValue("app"))
	for _, m := range a.machines {
		if m.id == r.PathValue("id") {
			return a, m, nil
		}
	}
	return a, nil, fail(http.StatusNotFound, "machine not found")
}

// locked refuses a request that does not carry the nonce of a live lease. [spec] documents 409 for update and delete and calls a lease "an exclusive lock on modifying a Machine"; the text is [go] flaps_machines_test.go.
func (m *fakeMachine) locked(r *http.Request) *apiError {
	if m.lease == nil || !time.Now().Before(m.lease.expires) || r.Header.Get("fly-machine-lease-nonce") == m.lease.nonce {
		return nil
	}
	return &apiError{http.StatusConflict, map[string]any{"status": "error", "code": "invalid", "error": fmt.Sprintf("machine ID %s lease currently held by %s", m.id, m.lease.owner), "message": fmt.Sprintf("machine ID %s lease currently held by %s", m.id, m.lease.owner)}}
}

func (f *fake) getMachine(r *http.Request, _ map[string]any) (int, any, *apiError) {
	_, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	id := r.URL.Query().Get("version")
	if id == "" {
		now := f.read(m)
		if now == nil {
			return 0, nil, fail(http.StatusNotFound, "machine not found")
		}
		return http.StatusOK, now, nil
	}
	for _, v := range m.versions {
		if v.id == id {
			out := f.showMachine(m, v.config, v.digest)
			out["version"], out["instance_id"] = v.id, v.id
			if f.noOldDigest {
				out["image_ref"] = map[string]any{}
			}
			return http.StatusOK, out, nil
		}
	}
	return 0, nil, fail(http.StatusNotFound, "machine version not found")
}

func (f *fake) listVersions(r *http.Request, _ map[string]any) (int, any, *apiError) {
	_, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	out := []any{}
	for _, v := range slices.Backward(m.versions) {
		out = append(out, map[string]any{"version": v.id, "user_config": v.config}) // [spec] MachineVersion
	}
	return http.StatusOK, out, nil
}

// checkConfig refuses what Fly is documented to refuse. [spec] has 400 for a bad config on update and no status at all for create. How an image that cannot be pulled is reported is [open], and the texts are [made].
func (f *fake) checkConfig(cfg map[string]any) *apiError {
	image := str(cfg["image"])
	if image == "" {
		return fail(http.StatusBadRequest, "config.image is required")
	}
	if f.registry[image] == "" {
		return fail(cmp.Or(f.refusal, http.StatusBadRequest), "failed to get manifest %s: manifest unknown", image)
	}
	// [spec] MachineGuest.memory_mb: a multiple of 256 for shared and of 1024 for performance CPUs, between 256 and 2048 or between 2048 and 8192 for each CPU.
	g := object(cfg["guest"])
	step, least, most := 256, 256, 2048
	if g["cpu_kind"] == "performance" {
		step, least, most = 1024, 2048, 8192
	}
	if cpus, mem := num(g["cpus"]), num(g["memory_mb"]); cpus < 1 || mem%step != 0 || mem < cpus*least || mem > cpus*most {
		return fail(http.StatusBadRequest, "invalid config.guest: %d MiB for %d %v CPUs", mem, cpus, g["cpu_kind"])
	}
	for k, v := range object(cfg["metadata"]) {
		if _, ok := v.(string); !ok {
			return fail(http.StatusBadRequest, "config.metadata.%s must be a string", k)
		}
	}
	return nil
}

func (f *fake) createMachine(r *http.Request, in map[string]any) (int, any, *apiError) {
	a, name := f.app(r.PathValue("app")), str(in["name"])
	cfg := object(in["config"])
	if err := f.checkConfig(cfg); err != nil {
		return 0, nil, err
	}
	for _, m := range a.live() {
		// [spec] CreateMachineRequest.name: unique within the app as far as Fly can tell; the names of destroyed Machines are free again. The status is [open].
		if m.name == name && !f.duplicateNames {
			return 0, nil, fail(cmp.Or(f.refusal, http.StatusBadRequest), "a Machine named %q already exists", name)
		}
	}
	f.serial++
	m := &fakeMachine{id: fmt.Sprintf("e%013d", f.serial), name: name, region: str(in["region"]), created: time.Now(), state: "created"}
	a.machines = append(a.machines, m)
	f.setConfig(m, cfg, in)
	m.event(f, "launch", "created", nil)
	if in["skip_launch"] == true {
		// [spec] skip_launch: the Machine is created but not started.
		m.after(time.Second, func() { m.event(f, "stop", "stopped", nil) })
	} else {
		m.after(time.Second, func() { f.boot(a, m) })
	}
	out := f.showMachine(m, m.config, f.digest(m.config))
	if ttl := num(in["lease_ttl"]); ttl > 0 {
		// [spec] CreateMachineRequest.lease_ttl: the response has the nonce.
		m.lease = &fakeLease{nonce: f.ulid(), owner: "someone@example.com", expires: time.Now().Add(time.Duration(ttl) * time.Second)}
		out["nonce"] = m.lease.nonce
	}
	return http.StatusOK, out, nil
}

func (f *fake) setConfig(m *fakeMachine, cfg, in map[string]any) {
	m.before = nil
	if m.config != nil {
		m.before = f.showMachine(m, m.config, f.digest(m.config))
	}
	m.oldChecks = nil
	if f.staleChecks {
		m.oldChecks = f.checks(m)
	}
	submitted, _ := clone(cfg)
	m.config, _ = clone(cfg)
	m.version, m.updated, m.restarts, m.events = f.ulid(), time.Now(), 0, nil // [spec] events are those of the current version
	m.started, m.labelled = time.Time{}, time.Time{}
	m.minSecrets = num(in["min_secrets_version"])
	m.versions = append(m.versions, fakeVersion{m.version, submitted, f.digest(cfg)})
}

func (m *fakeMachine) event(f *fake, kind, status string, request map[string]any) {
	m.state = status
	e := map[string]any{"id": f.ulid(), "type": kind, "status": status, "source": "flyd", "timestamp": m.now().UnixMilli()}
	if request != nil {
		e["request"] = request
	}
	m.events = append([]map[string]any{e}, m.events...)
	m.events = m.events[:min(5, len(m.events))] // [spec] "Up to 5 of the most recent events", newest first
}

// boot starts the container after a second.
func (f *fake) boot(a *fakeApp, m *fakeMachine) {
	m.event(f, "start", "starting", nil)
	m.after(time.Second, func() {
		m.event(f, "start", "started", nil)
		m.started = m.now()
		m.boots++
		m.sees = map[string]string{}
		for k, v := range object(m.config["env"]) {
			m.sees[k] = str(v)
		}
		// [spec] min_secrets_version guarantees that version. Without it Fly looks the current one up itself; the fake lets that lookup lag like any other read, which is [open].
		for k, s := range a.secretsAt(m.minSecrets, m.now()) {
			if _, both := m.sees[k]; both {
				f.t.Errorf("%s starts with %s as env and as secret; Fly does not say which one wins", m.name, k)
			}
			m.sees[k] = s.value
		}
		f.entries = append(f.entries, logEntry{a.name, m.id, "started " + m.sees["GREETING"], m.now()})
		if args, _ := object(m.config["init"])["cmd"].([]any); len(args) > 0 && str(object(m.config["restart"])["policy"]) == "no" {
			f.command(a, m, str(args[0]))
			return
		}
		if f.behaviour[f.digest(m.config)] == "crash" {
			m.after(time.Second, func() { f.exited(a, m, 1) })
		}
		if f.behaviour[f.digest(m.config)] == "late" {
			m.after(3*time.Second, func() { f.exited(a, m, 1) })
		}
		if f.behaviour[f.digest(m.config)] == "once" {
			m.after(time.Second, func() { f.exited(a, m, 0) })
		}
	})
}

// command models a container that runs a command once: "fail" ends with code 3, "oom" is killed for its memory, "hang" does not end, and any other works for two seconds and succeeds.
func (f *fake) command(a *fakeApp, m *fakeMachine, what string) {
	ran := ranCommand{image: str(m.config["image"]), config: m.config, sees: m.sees}
	for _, o := range a.machines {
		if o != m && o.state != "destroyed" {
			ran.beside = append(ran.beside, o.name+" "+str(o.config["image"])+" "+o.state)
		}
	}
	f.commands = append(f.commands, ran)
	f.entries = append(f.entries, logEntry{a.name, m.id, "one table changed", m.now().Add(time.Millisecond)})
	switch what {
	case "hang":
	case "fail":
		m.after(2*time.Second, func() { f.exited(a, m, 3) })
	case "oom":
		m.after(2*time.Second, func() {
			m.event(f, "exit", "stopped", map[string]any{"exit_event": map[string]any{"exit_code": 137, "oom_killed": true}})
		})
	default:
		m.after(2*time.Second, func() { f.exited(a, m, 0) })
	}
}

// vmNoise is what Fly itself logs around a crash, under the same provider "app" as the container's own output. [live]
var vmNoise = []string{
	"2026/12/24 22:36:49 INFO SSH listening listen_address=[fdaa:51:20d9:a7b:269:69d5:721b:2]:22",
	"\x1b[32m INFO\x1b[0m Main child exited normally with code: 1",
	"\x1b[32m INFO\x1b[0m Starting clean up.",
	"\x1b[32m INFO\x1b[0m All remaining guest processes reaped",
	"\x1b[32m INFO\x1b[0m Starting filesystem shutdown",
	"\x1b[32m INFO\x1b[0m Guest filesystem shutdown complete",
	"\x1b[33m WARN\x1b[0m can't run hallpass: an unhandled IO error occurred: No child process (os error 10)",
	"[    1.450046] reboot: Restarting system",
	"2026-12-24T22:36:55.142940771 [01MAN35WJKVMCZ06N1XG36ER26:main] Running Firecracker v1.17.0",
	"2026-12-24T22:36:55.143173209 [01MAN35WJKVMCZ06N1XG36ER26:main] Listening on API socket (\"/fc.sock\").",
	"\x1b[32m INFO\x1b[0m Starting init (commit: e0785f4b)...",
	"\x1b[32m INFO\x1b[0m Preparing to run: `/app` as root",
}

// exited models a container that exits by itself. [go] MachineRequest.exit_event and restart_count, as [ctl] internal/machine reads them to detect a crash loop.
func (f *fake) exited(a *fakeApp, m *fakeMachine, code int) {
	if code != 0 {
		f.entries = append(f.entries, logEntry{a.name, m.id, "panic: no config, token is " + m.sees["API_KEY"], m.now()})
	}
	for i, text := range vmNoise {
		f.entries = append(f.entries, logEntry{a.name, m.id, text, m.now().Add(time.Duration(i+1) * time.Microsecond)}) // [live] no two lines have the same time
	}
	policy := str(object(m.config["restart"])["policy"])
	m.restarts++
	m.event(f, "exit", "stopped", map[string]any{"restart_count": m.restarts, "exit_event": map[string]any{"exit_code": code, "requested_stop": false, "restarting": policy == "always", "exited_at": m.now().Format(time.RFC3339Nano)}})
	if policy == "always" {
		m.after(time.Second, func() { f.boot(a, m) })
	}
}

func (a *fakeApp) secretsAt(least int, now time.Time) map[string]fakeSecret {
	n := len(a.history)
	for n > least && n > 0 && now.Sub(a.history[n-1].at) < lag {
		n--
	}
	if n == 0 {
		return nil
	}
	return a.history[n-1].values
}

// checks reports the health checks. Names are from [spec] CheckStatus.name.
func (f *fake) checks(m *fakeMachine) []map[string]any {
	type def struct {
		name string
		cfg  map[string]any
	}
	var defs []def
	for i, s := range objects(m.config["services"]) {
		for _, c := range objects(s["checks"]) {
			defs = append(defs, def{fmt.Sprintf("servicecheck-%02d-%s-%d", i, c["type"], num(s["internal_port"])), c})
		}
	}
	top := object(m.config["checks"])
	for _, k := range sortedKeys(top) {
		defs = append(defs, def{k, object(top[k])})
	}
	behaviour := f.behaviour[f.digest(m.config)]
	var out []map[string]any
	// [live] A metadata update forgets the results for about 25 seconds. The check has the very time of the event, and afterwards the old result is back.
	if m.state == "started" && time.Since(m.labelled) < 25*time.Second {
		for _, d := range defs {
			out = append(out, map[string]any{"name": d.name, "status": "warning", "output": "waiting for status update", "updated_at": m.labelled.Format(time.RFC3339Nano)})
		}
		return out
	}
	for _, d := range defs {
		grace, _ := time.ParseDuration(str(d.cfg["grace_period"]))
		interval, _ := time.ParseDuration(str(d.cfg["interval"]))
		first := m.started.Add(grace)
		waiting := m.state != "started" || time.Now().Before(first)
		var old map[string]any
		if i := slices.IndexFunc(m.oldChecks, func(c map[string]any) bool { return c["name"] == d.name }); i >= 0 {
			old = m.oldChecks[i]
		}
		if waiting || behaviour == "mute" {
			if waiting && old != nil {
				out = append(out, old)
			} else if f.pendingChecks {
				out = append(out, map[string]any{"name": d.name, "status": "critical", "output": "waiting for the first check", "updated_at": m.updated.Format(time.RFC3339Nano)})
			}
			continue
		}
		last := first.Add(time.Since(first).Truncate(max(interval, time.Second)))
		c := map[string]any{"name": d.name, "status": "passing", "output": "200 OK", "updated_at": last.Format(time.RFC3339Nano)}
		if behaviour == "sick" {
			c["status"], c["output"] = "critical", "connect: connection refused"
		}
		if old != nil && old["status"] == c["status"] {
			c["updated_at"] = old["updated_at"]
		}
		out = append(out, c)
	}
	return out
}

func (f *fake) updateMachine(r *http.Request, in map[string]any) (int, any, *apiError) {
	a, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	if err := m.locked(r); err != nil {
		return 0, nil, err
	}
	// [spec] UpdateMachineRequest.current_version: if it is not the current one, the request fails with 409 and nothing changes. The text is [made].
	if v := str(in["current_version"]); v != "" && v != m.version {
		return 0, nil, fail(http.StatusConflict, "machine version mismatch: current version is %s", m.version)
	}
	if m.state == "destroyed" {
		return 0, nil, fail(http.StatusPreconditionFailed, "machine is destroyed") // [made]
	}
	cfg := object(in["config"])
	if err := f.checkConfig(cfg); err != nil {
		return 0, nil, err
	}
	// [docs] machines/api/machines-resource: a stopped Machine stays stopped, a started one starts again; skip_launch leaves it stopped.
	start := m.state != "stopped" && in["skip_launch"] != true
	f.setConfig(m, cfg, in)
	m.event(f, "update", "replacing", nil)
	m.after(time.Second, func() {
		m.event(f, "update", "stopped", nil) // [docs] machines/machine-states: it can briefly show this even if it ends up started
		if start {
			m.after(time.Second, func() { f.boot(a, m) })
		}
	})
	return http.StatusOK, f.showMachine(m, m.config, f.digest(m.config)), nil
}

func (f *fake) startMachine(r *http.Request, _ map[string]any) (int, any, *apiError) {
	a, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	if err := m.locked(r); err != nil {
		return 0, nil, err
	}
	previous := m.state
	switch {
	case m.state == "started" || m.state == "starting":
	case m.state == "stopped" && m.then == nil:
		f.boot(a, m)
	default:
		// [docs] machines/machine-states: "A start request sent during an update fails with a 412 error".
		return 0, nil, fail(http.StatusPreconditionFailed, "unable to start machine from current state: '%s'", m.state)
	}
	return http.StatusOK, map[string]any{"previous_state": previous}, nil
}

func (f *fake) stopMachine(r *http.Request, _ map[string]any) (int, any, *apiError) {
	_, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	if err := m.locked(r); err != nil {
		return 0, nil, err
	}
	if m.state != "stopped" || m.then != nil {
		m.event(f, "stop", "stopping", nil)
		m.after(time.Second, func() {
			m.event(f, "exit", "stopped", map[string]any{"exit_event": map[string]any{"exit_code": 143, "requested_stop": true}})
		})
	}
	return http.StatusOK, map[string]any{"ok": true}, nil
}

func (f *fake) deleteMachine(r *http.Request, _ map[string]any) (int, any, *apiError) {
	_, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	if m.state == "destroyed" {
		return http.StatusOK, map[string]any{"ok": true}, nil // [spec] succeeds without doing anything
	}
	if err := m.locked(r); err != nil {
		return 0, nil, err
	}
	// [spec] 412 unless it is stopped, suspended, failed, pending or archived, or force is set.
	if !slices.Contains([]string{"stopped", "suspended", "failed", "pending", "archived"}, m.state) && r.URL.Query().Get("force") != "true" {
		return 0, nil, fail(http.StatusPreconditionFailed, "machine is %s", m.state)
	}
	m.then = nil
	m.event(f, "destroy", "destroyed", nil)
	return http.StatusOK, map[string]any{"ok": true}, nil
}

func (f *fake) patchMetadata(r *http.Request, in map[string]any) (int, any, *apiError) {
	_, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	if err := m.locked(r); err != nil {
		return 0, nil, err
	}
	if v := str(in["machine_version"]); v != "" && v != m.version {
		return 0, nil, fail(http.StatusPreconditionFailed, "machine_version is not the current version") // [spec] 412
	}
	cfg, _ := clone(m.config)
	for k, v := range object(in["metadata"]) {
		setMeta(cfg, k, str(v)) // [spec] null and "" remove a key, others stay
	}
	m.config = cfg
	stored, _ := clone(cfg)
	last := &m.versions[len(m.versions)-1]
	if f.metaVersions {
		m.version = f.ulid()
		m.versions = append(m.versions, fakeVersion{m.version, stored, last.digest})
	} else {
		last.config = stored
	}
	m.labelled = time.UnixMilli(m.now().UnixMilli())
	m.event(f, "metadata_update", m.state, nil) // [live] with the state the Machine is in
	return http.StatusNoContent, nil, nil
}

func (f *fake) getLease(r *http.Request, _ map[string]any) (int, any, *apiError) {
	_, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	if m.lease == nil || !time.Now().Before(m.lease.expires) {
		return 0, nil, fail(http.StatusNotFound, "lease not found") // [spec] 404
	}
	return http.StatusOK, m.showLease(), nil
}

func (m *fakeMachine) showLease() map[string]any {
	return map[string]any{"status": "success", "data": map[string]any{
		"nonce": m.lease.nonce, "expires_at": m.lease.expires.Unix(), "owner": m.lease.owner, "description": m.lease.description, "version": m.version,
	}}
}

func (f *fake) createLease(r *http.Request, in map[string]any) (int, any, *apiError) {
	_, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	if m.state == "destroyed" {
		return 0, nil, fail(http.StatusPreconditionFailed, "machine is destroyed") // [made]
	}
	if err := m.locked(r); err != nil {
		return 0, nil, err
	}
	ttl := time.Duration(cmp.Or(num(in["ttl"]), 60)) * time.Second // [spec] default 60
	if m.lease == nil || !time.Now().Before(m.lease.expires) {
		// [spec] a nonce of a lease that is gone creates a new one.
		m.lease = &fakeLease{nonce: f.ulid(), owner: "someone@example.com", description: str(in["description"])}
	}
	m.lease.expires = time.Now().Add(ttl)
	return http.StatusCreated, m.showLease(), nil
}

func (f *fake) deleteLease(r *http.Request, _ map[string]any) (int, any, *apiError) {
	_, m, err := f.find(r)
	if err != nil {
		return 0, nil, err
	}
	if m.lease == nil || !time.Now().Before(m.lease.expires) {
		return 0, nil, fail(http.StatusNotFound, "lease not found") // [spec] 404
	}
	if r.Header.Get("fly-machine-lease-nonce") != m.lease.nonce {
		return 0, nil, fail(http.StatusForbidden, "nonce does not match") // [spec] 403
	}
	m.lease = nil
	return http.StatusOK, map[string]any{"ok": true}, nil
}

func (f *fake) listSecrets(r *http.Request, _ map[string]any) (int, any, *apiError) {
	a := f.app(r.PathValue("app"))
	least, _ := strconv.Atoi(r.URL.Query().Get("min_version")) // [spec] "Use it to read your own writes"
	out := []any{}
	values := a.secretsAt(least, time.Now())
	for _, k := range sortedKeys(values) {
		out = append(out, map[string]any{"name": k, "digest": values[k].digest})
	}
	return http.StatusOK, map[string]any{"secrets": out}, nil
}

func (f *fake) writeSecrets(r *http.Request, in map[string]any) (int, any, *apiError) {
	a := f.app(r.PathValue("app"))
	out := []any{}
	next := maps.Clone(a.secrets)
	for k, v := range object(in["values"]) {
		if v == nil {
			delete(next, k)
			out = append(out, map[string]any{"name": k}) // [spec] a deleted secret has no digest
			continue
		}
		salt := ""
		if f.saltedDigests {
			salt = f.ulid()
		}
		sum := sha256.Sum256([]byte(salt + str(v)))
		next[k] = fakeSecret{str(v), hex.EncodeToString(sum[:8])}
		out = append(out, map[string]any{"name": k, "digest": next[k].digest, "value": v}) // [spec] AppSecret.value is in this answer
	}
	a.secrets = next
	a.history = append(a.history, secretsVersion{time.Now(), next})
	return http.StatusOK, map[string]any{"secrets": out, "version": len(a.history)}, nil
}

func (f *fake) listIPs(r *http.Request, _ map[string]any) (int, any, *apiError) {
	return http.StatusOK, map[string]any{"ips": f.app(r.PathValue("app")).ips}, nil
}

func (f *fake) assignIP(r *http.Request, in map[string]any) (int, any, *apiError) {
	a := f.app(r.PathValue("app"))
	// [go] flaps_ip_assignments.go has the types and the shape. Whether asking twice gives a second address is [open]; here it does, because that is what a careless retry would suffer from.
	n := len(a.ips) + 1
	ip := map[string]any{"ip": fmt.Sprintf("2a09:8280:1::%d", n), "region": "global", "created_at": time.Now().Format(time.RFC3339Nano)}
	switch in["type"] {
	case "v6":
	case "shared_v4":
		ip = map[string]any{"ip": "66.241.125.1", "shared": true}
	default:
		return 0, nil, fail(http.StatusBadRequest, "unexpected type %v", in["type"])
	}
	a.ips = append(a.ips, ip)
	return http.StatusOK, ip, nil
}

func (f *fake) listVolumes(r *http.Request, _ map[string]any) (int, any, *apiError) {
	return http.StatusOK, append([]map[string]any{}, f.app(r.PathValue("app")).volumes...), nil
}

func (f *fake) listCertificates(r *http.Request, _ map[string]any) (int, any, *apiError) {
	out := []any{}
	for _, host := range f.app(r.PathValue("app")).certs {
		out = append(out, map[string]any{"hostname": host})
	}
	return http.StatusOK, map[string]any{"certificates": out, "total_count": len(out)}, nil
}

// logs serves pages of 10 lines newer than next_token, oldest first; [live] Fly has 100 on a page. [docs] monitoring/logs-api-options: next_token is a time in nanoseconds, lines are kept for about a week.
func (f *fake) logs(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.app(r.PathValue("app")); a == nil {
		send(w, http.StatusNotFound, map[string]any{"error": "app not found"})
		return
	}
	token, _ := strconv.ParseInt(r.URL.Query().Get("next_token"), 10, 64)
	instance, last := r.URL.Query().Get("instance"), token
	data := []any{}
	for i, e := range f.entries {
		at := e.at.UnixNano()
		old := at < token || at == token && !f.repeatedLogs
		if time.Since(e.at) < f.logDelay || e.app != r.PathValue("app") || instance != "" && instance != e.instance || old || len(data) == 10 {
			continue
		}
		last = at
		data = append(data, map[string]any{"id": strconv.Itoa(i + 1), "attributes": map[string]any{"timestamp": e.at.Format(time.RFC3339Nano), "message": e.text, "instance": e.instance, "level": "info", "region": "nrt"}})
	}
	send(w, http.StatusOK, map[string]any{"data": data, "meta": map[string]any{"next_token": strconv.FormatInt(last, 10)}})
}

// serveRegistry answers the two requests of the registry API a manifest lookup makes. [ctl] logs in to registry.fly.io as "x" with the token.
func (f *fake) serveRegistry(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, password, _ := r.BasicAuth(); r.Host == "registry.fly.io" && !strings.Contains(testToken, cmp.Or(password, "none")) {
		w.Header().Set("WWW-Authenticate", `Basic realm="registry.fly.io"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v2/")
	if path == "" {
		w.WriteHeader(http.StatusOK)
		return
	}
	repo, ref, _ := strings.Cut(path, "/manifests/")
	if r.Host != "index.docker.io" {
		repo = r.Host + "/" + repo
	}
	digest := cmp.Or(f.registry[repo+":"+ref], f.registry[repo+"@"+ref])
	if digest == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
	w.Header().Set("Content-Length", "2")
	w.Header().Set("Docker-Content-Digest", digest)
	w.WriteHeader(http.StatusOK)
}

var errCut = errors.New("read: connection reset by peer")

// wire is one caller's connection to the fake. It can break after a given write, once or for good.
type wire struct {
	base http.RoundTripper

	mu      sync.Mutex
	writes  []string               // every write sent, such as "POST /v1/apps/web/machines"
	at      int                    // lose the answer to this write, counted from 1
	matches func(line string) bool // or to the first one that matches
	before  bool                   // break before the write arrives instead of after it worked
	dead    bool                   // the caller died: nothing gets through any more
	once    bool                   // only the one answer is lost
	hit     string                 // the write that was cut
	meet    func()                 // called before each create of a Machine is sent
}

func (w *wire) RoundTrip(r *http.Request) (*http.Response, error) {
	line := r.Method + " " + r.URL.Path
	w.mu.Lock()
	if w.dead {
		w.mu.Unlock()
		return nil, errCut
	}
	cut := false
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.writes = append(w.writes, line)
		cut = w.hit == "" && (len(w.writes) == w.at || w.matches != nil && w.matches(line))
	}
	if cut {
		w.hit, w.dead = line, !w.once
	}
	w.mu.Unlock()
	if cut && w.before {
		return nil, errCut
	}
	if w.meet != nil && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/machines") {
		w.meet()
	}
	resp, err := w.base.RoundTrip(r)
	if cut && err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return nil, errCut
	}
	return resp, err
}

// sent counts the writes whose line contains part.
func (w *wire) sent(part string) (n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, line := range w.writes {
		if strings.Contains(line, part) {
			n++
		}
	}
	return n
}

// target returns a Target of its own connection to the fake.
func (f *fake) target(change func(*Config)) (*Target, *wire) {
	f.t.Helper()
	w := &wire{base: f.transport}
	cfg := Config{Token: deployer.NewSecret(testToken), Org: "acme", Region: "nrt", Transport: w}
	if change != nil {
		change(&cfg)
	}
	target, err := New(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	return target, w
}
