package argocd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/nsgo-dev/nsgo-deployer"
)

func TestDeploy(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	o := w.deployTag(target, "2.9.0")
	o.works(t, "commit "+w.tip("main")[:7]+" is on main", "waiting for Argo CD to look at commit", "Deployment/web: 1 of 1 replicas available")
	if want := []string{"File/" + kustomizing, "Commit/main"}; !slices.Equal(o.done, want) {
		t.Errorf("done: %v", o.done)
	}
	if w.asked == 0 || w.commits() != 1 {
		t.Errorf("asked %d times for a refresh, made %d commits", w.asked, w.commits())
	}
	if got, want := w.server("log", "-1", "--format=%B", "main"), "Deploy web 2.9.0\n\nImage: ghcr.io/acme/web:2.9.0, before ghcr.io/acme/web:2.8.1\nMade with nsgo-deployer for the Argo CD application argocd/web."; got != want {
		t.Errorf("the commit says %q", got)
	}
	o = w.deployTag(target, "2.9.0")
	o.works(t)
	if !o.plan.Empty() || w.commits() != 1 {
		t.Errorf("deploying it again changes %v and leaves %d commits", o.plan.Changes, w.commits())
	}
}

// Argo CD syncs a commit after ours, because a bot commits all the time.
func TestBotCommits(t *testing.T) {
	w := newWorld(t)
	n := 0
	w.step = func() {
		n++
		w.push("main", map[string]string{"apps/api/deployment.yaml": deployment("api", "api", fmt.Sprintf("ghcr.io/acme/api:%d", n))})
	}
	w.deployTag(w.target(nil), "2.9.0").works(t)
	if n < 3 {
		t.Errorf("only %d commits by the bot", n)
	}
}

// The status speaks of the time before the commit for a while: everything is Synced and Healthy, with the old image.
func TestSlowArgo(t *testing.T) {
	w := newWorld(t)
	w.slow = 100
	w.deployTag(w.target(nil), "2.9.0").works(t)
	if w.steps < 100 {
		t.Errorf("done after %d steps", w.steps)
	}
}

// A comparison from before the commit takes our annotation away.
func TestStaleComparison(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	p := w.plan(target, "2.9.0")
	w.stale = w.tip("main")
	o := w.carry(t.Context(), p, "2.9.0")
	o.works(t)
	if w.asked < 2 {
		t.Errorf("asked %d times", w.asked)
	}
	if w.steps > 30 {
		t.Errorf("waited %d steps, as if for the next look by itself", w.steps)
	}
}

// Going back to the image that still runs: Git named another one in between, which never got into the cluster. The old status looks like success.
func TestBackToTheRunningImage(t *testing.T) {
	w := newWorld(t)
	w.push("main", map[string]string{kustomizing: strings.ReplaceAll(w.host.file("main", kustomizing), "2.8.1", "2.9.0")})
	w.slow = 20
	o := w.deployTag(w.target(nil), "2.8.1")
	o.works(t)
	if w.steps < 20 || w.commits() != 1 {
		t.Errorf("done after %d steps with %d commits", w.steps, w.commits())
	}
}

func TestRefreshForbidden(t *testing.T) {
	w := newWorld(t)
	w.forbidden = []string{"PATCH applications"}
	w.deployTag(w.target(nil), "2.9.0").works(t, "Argo CD cannot be asked to look at Git now", "applications is forbidden")
}

// Argo CD keeps what the branches point to for three minutes, so by itself it can compare with the commit before ours more than once.
func TestRefreshForbiddenAndStale(t *testing.T) {
	start := func(t *testing.T, stale int) *world {
		w := newWorld(t)
		w.forbidden = []string{"PATCH applications"}
		old, at, looks := w.tip("main"), w.app.Status.ReconciledAt, 0
		w.step = func() {
			if w.app.Status.ReconciledAt != at {
				at = w.app.Status.ReconciledAt
				looks++
			}
			if w.stale = ""; looks < stale {
				w.stale = old
			}
		}
		return w
	}
	t.Run("for a while", func(t *testing.T) {
		w := start(t, 2)
		w.deployTag(w.target(nil), "2.9.0").works(t)
	})
	t.Run("for ever", func(t *testing.T) {
		w := start(t, hang)
		w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrPending, "Argo CD has not looked at commit "+w.tip("main")[:7]+" for 10m0s")
		if d := time.Duration(w.steps) * poll; d > limit+time.Minute {
			t.Errorf("gave up after %v", d)
		}
	})
}

// The release before crashed and missed its deadline. That is not the fault of the one that repairs it.
func TestRepair(t *testing.T) {
	w := newWorld(t)
	w.bad = []string{image("2.8.1")}
	d := w.deployments["web"]
	d.Status.AvailableReplicas, d.Status.ReadyReplicas = 0, 0
	d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}
	w.health = "Degraded" // for another reason too
	w.kubernetes()
	w.argo()
	w.deployTag(w.target(nil), "2.9.0").works(t, "is already Degraded", "was not before")
}

func TestCrash(t *testing.T) {
	w := newWorld(t)
	w.bad = []string{image("2.9.0")}
	w.logs["web-2-a"] = "\x1b[31mno database\x1b[0m at " + marker + "\x1b[2K"
	target := w.target(nil)
	o := w.deployTag(target, "2.9.0")
	o.fails(t, deployer.ErrUnhealthy, "Deployment/web: pod web-2-a: CrashLoopBackOff: the container exited with code 1", "last log lines:\nno database at [secret]", "Commit "+w.tip("main")[:7]+" stays in Git. Roll back or deploy a fix", "already done: update File/"+kustomizing+", create Commit/main")
	if strings.Contains(o.err.Error(), "terminate") {
		t.Error("no sync is running that could be terminated")
	}
	if w.steps > 20 {
		t.Errorf("took %d steps to see that the pods crash", w.steps)
	}

	all, err := target.Releases(t.Context(), "web")
	if err != nil || len(all) != 2 || all[1].Image != image("2.8.1") {
		t.Fatalf("%+v: %v", all, err)
	}
	p, err := target.PlanRollback(t.Context(), "web", all[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	w.carry(t.Context(), p, "2.8.1").works(t, "only the image goes back", "Roll back web to 2.8.1")
	if w.commits() != 2 {
		t.Errorf("%d commits", w.commits())
	}
}

// The deadline of the Deployment can end while the pods only wait.
func TestDeadline(t *testing.T) {
	w := newWorld(t)
	w.bad = []string{image("2.9.0")}
	w.step = func() {
		d := w.deployments["web"]
		if d.Generation == 2 && d.Status.ObservedGeneration == 2 {
			d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded", Message: marker}}
			w.pods = nil
		}
	}
	w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "ProgressDeadlineExceeded: [secret]")
}

func TestPaused(t *testing.T) {
	w := newWorld(t)
	w.bad = []string{image("2.9.0")}
	w.deployments["web"].Spec.Paused = true
	w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "Deployment/web is paused")
}

func TestNoQuota(t *testing.T) {
	w := newWorld(t)
	w.bad = []string{image("2.9.0")}
	w.step = func() {
		if d := w.deployments["web"]; d.Status.ObservedGeneration == 2 {
			w.pods = nil
			d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: "exceeded quota"}}
		}
	}
	w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "FailedCreate: exceeded quota")
}

func TestSyncFails(t *testing.T) {
	w := newWorld(t)
	w.syncFails[image("2.9.0")] = 1
	target := w.target(nil)
	o := w.deployTag(target, "2.9.0")
	commit := w.tip("main")[:7]
	o.fails(t, deployer.ErrUnhealthy, "Argo CD could not apply commit "+commit+": one or more objects failed to apply, reason: [secret]", "\nJob/migrate: field is immutable: [secret]\nCommit "+commit+" stays in Git, and Argo CD tries again with the next commit to the branch. Roll back or deploy a fix")

	// Waiting again tells the same: the sync was before this wait, but it is of a commit with this image.
	p := w.plan(target, "2.9.0")
	if !p.Empty() {
		t.Fatalf("changes %v", p.Changes)
	}
	w.carry(t.Context(), p, "2.9.0").fails(t, deployer.ErrUnhealthy, "could not apply", "Git still names "+image("2.9.0"))
	if w.commits() != 1 {
		t.Errorf("%d commits", w.commits())
	}
}

// The commit that failed may be the one of a bot on top of ours.
func TestSyncOfLaterCommitFails(t *testing.T) {
	w := newWorld(t)
	w.syncFails[image("2.9.0")] = 1
	bot := ""
	w.step = func() {
		if bot == "" {
			bot = w.push("main", map[string]string{"apps/api/deployment.yaml": "a: 1\n"})
		}
	}
	w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "could not apply commit "+w.tip("main")[:7])
}

// While Argo CD tries again by itself, nothing has failed.
func TestSyncRetries(t *testing.T) {
	w := newWorld(t)
	w.syncFails[image("2.9.0")], w.retries = 3, true
	w.deployTag(w.target(nil), "2.9.0").works(t, "retry 2 (one or more objects failed to apply, reason: [secret]")
}

// With unlimited retries, a sync that always fails has no end of its own.
func TestSyncRetriesForEver(t *testing.T) {
	for _, pause := range []int{1, 90} { // 90 steps are the three minutes Argo CD waits at most
		w := newWorld(t)
		w.syncFails[image("2.9.0")], w.retries, w.pause = hang, true, pause
		o := w.deployTag(w.target(nil), "2.9.0")
		o.fails(t, deployer.ErrUnhealthy, "no progress for 10m0s: Argo CD is syncing commit "+w.tip("main")[:7], "one or more objects failed to apply", "terminate that one in Argo CD if it does not end")
		if d := time.Duration(w.steps) * poll; d < limit || d > limit+time.Duration(tries*pause)*poll+2*time.Minute {
			t.Errorf("gave up after %v with a pause of %d steps", d, pause)
		}
	}
}

// failedBefore leaves a failed sync of an old commit behind.
func (w *world) failedBefore() {
	old := w.app.Status.Sync.Revision
	w.app.Status.OperationState = operationState{Phase: "Failed", Message: "it broke long ago", StartedAt: "2025-12-31T00:00:00Z"}
	w.app.Status.OperationState.SyncResult.Revision = old
	w.app.Status.Conditions = []condition{{"SyncError", "Failed last sync attempt to [" + old + "]: it broke long ago"}}
}

// A hook that runs after the rollout fails. The new version serves all the same, and doing it again does not make a success of it.
func TestHookAfterRolloutFails(t *testing.T) {
	w := newWorld(t)
	w.hookFails = true
	target := w.target(nil)
	first := w.deployTag(target, "2.9.0")
	commit := w.tip("main")[:7]
	first.fails(t, deployer.ErrUnhealthy, "Commit "+commit+" stays in Git")
	again := w.deployTag(target, "2.9.0")
	again.fails(t, deployer.ErrUnhealthy, "Git still names "+image("2.9.0"))
	for _, err := range []error{first.err, again.err} {
		has(t, err.Error(), image("2.9.0")+" runs in Deployment/web, but the sync of commit "+commit+" failed: one or more synchronization tasks completed unsuccessfully\n", ". Sync Application argocd/web again in Argo CD, roll back or deploy a fix")
		if strings.Contains(err.Error(), "could not apply") || strings.Contains(err.Error(), "next commit") {
			t.Error(err)
		}
	}
	if !again.plan.Empty() || w.commits() != 1 {
		t.Errorf("a second commit: %v", again.plan.Changes)
	}

	// Somebody repairs the hook and syncs again.
	w.hookFails = false
	w.app.Status.OperationState.Phase = "Succeeded"
	w.deployTag(target, "2.9.0").works(t)
}

func TestFailureFromBefore(t *testing.T) {
	w := newWorld(t)
	w.failedBefore()
	w.deployTag(w.target(nil), "2.9.0").works(t)
}

// A sync of the commit before ours starts late and fails.
func TestSyncOfEarlierCommitFails(t *testing.T) {
	w := newWorld(t)
	before := w.tip("main")
	w.step = func() {
		if w.steps == 1 {
			w.app.Status.OperationState = operationState{Phase: "Failed", Message: "it broke", StartedAt: "2026-01-01T00:00:01Z"}
			w.app.Status.OperationState.SyncResult.Revision = before
			w.slow = 5
		}
	}
	w.deployTag(w.target(nil), "2.9.0").works(t)
}

// The same image has failed before, was taken back in Git, and is deployed again. Argo CD still thinks of the first attempt.
func TestSameImageFailedBefore(t *testing.T) {
	w := newWorld(t)
	bad := strings.ReplaceAll(w.host.file("main", kustomizing), "2.8.1", "2.9.0")
	good := w.host.file("main", kustomizing)
	first := w.push("main", map[string]string{kustomizing: bad})
	w.app.Status.OperationState = operationState{Phase: "Failed", Message: "it broke", StartedAt: "2025-12-31T00:00:00Z"}
	w.app.Status.OperationState.SyncResult.Revision = first
	w.app.Status.Sync.Status, w.app.Status.Sync.Revision, w.app.Status.Resources[0].Status = "OutOfSync", first, "OutOfSync"
	w.push("main", map[string]string{kustomizing: good})
	w.stale = first
	w.deployTag(w.target(nil), "2.9.0").works(t)
}

func TestCannotCompare(t *testing.T) {
	w := newWorld(t)
	w.cannotRead = 1
	w.deployTag(w.target(nil), "2.9.0").works(t, "Argo CD: ComparisonError")

	w = newWorld(t)
	w.cannotRead = hang
	o := w.deployTag(w.target(nil), "2.9.0")
	o.fails(t, deployer.ErrUnhealthy, "ComparisonError: Failed to load target state: https://git.example.com/acme/deploy: not found", "Argo CD looks again by itself")
	if w.steps < 30 {
		t.Errorf("gave up after %d steps", w.steps)
	}
}

func TestNobodySyncs(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		w := newWorld(t)
		w.automate(false)
		o := w.deployTag(w.target(nil), "2.9.0")
		o.fails(t, deployer.ErrPending, "automated sync is off for Application argocd/web; sync it in Argo CD")
		has(t, o.text, "automated sync is off: after the commit, sync Application argocd/web in Argo CD")
		if !strings.HasSuffix(errors.Unwrap(o.err).Error(), ": "+deployer.ErrPending.Error()) {
			t.Errorf("a program cannot take the reason out of %q", errors.Unwrap(o.err))
		}
	})
	t.Run("missing", func(t *testing.T) {
		w := newWorld(t)
		w.app.Spec.SyncPolicy.Automated = nil
		w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrPending, "automated sync is off")
	})
	t.Run("window", func(t *testing.T) {
		w := newWorld(t)
		w.closed = true
		w.failedBefore() // Argo CD leaves the old error in place while the window is closed
		w.project["syncWindows"] = []any{map[string]any{"kind": "allow"}}
		o := w.deployTag(w.target(nil), "2.9.0")
		o.fails(t, deployer.ErrPending, "project default has sync windows", "has failed: it broke long ago")
		has(t, o.text, "project default has sync windows, so Argo CD may sync this later")
	})
	t.Run("unknown", func(t *testing.T) {
		w := newWorld(t)
		w.closed = true
		w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrPending, "did not start a sync; look at Application argocd/web")
	})
}

// The window closes while the sync of our commit runs. It goes on by itself later.
func TestWindowClosesDuringSync(t *testing.T) {
	w := newWorld(t)
	w.blocked = true
	target := w.target(nil)
	o := w.deployTag(target, "2.9.0")
	commit := w.tip("main")[:7]
	o.fails(t, deployer.ErrPending, "Argo CD is syncing commit "+commit, "(Sync operation blocked by sync window); it goes on by itself when the window opens")
	if strings.Contains(strings.ToLower(o.err.Error()), "roll back") || strings.Contains(o.err.Error(), "terminate") {
		t.Error(o.err)
	}
	if d := time.Duration(w.steps) * poll; d < broken || d > broken+20*time.Second {
		t.Errorf("gave up after %v", d)
	}

	// It is in the way of another version just the same, and Argo CD cannot terminate it now.
	o = w.deployTag(target, "3.0.0")
	o.fails(t, deployer.ErrPending, "Argo CD is syncing commit "+commit, "it goes on by itself when the window opens, and Argo CD looks at this change after that")
	if strings.Contains(o.text, "terminate") {
		t.Error(o.text)
	}

	w.blocked = false
	w.deployTag(target, "3.0.0").works(t)
}

// A slow start is no reason to stop waiting because of the window.
func TestWindowClosesDuringRollout(t *testing.T) {
	w := newWorld(t)
	w.starting = 60
	w.step = func() {
		if w.deployments["web"].Generation == 2 && w.starting > 0 {
			w.blocked = true
			w.app.Operation = &operation{}
			w.app.Operation.Sync.Revision = w.app.Status.OperationState.SyncResult.Revision
			w.app.Status.OperationState.Phase = "Running"
		} else {
			w.blocked = false
		}
	}
	w.deployTag(w.target(nil), "2.9.0").works(t)
}

// A bot commits while the sync of our commit runs. When it ends, the status is that of the bot's commit, and no sync of that one was ever started.
func TestStatusBetweenTwoSyncs(t *testing.T) {
	w := newWorld(t)
	w.step = func() {
		if w.app.Status.OperationState.Phase == "Running" && w.slow == 0 {
			w.push("main", map[string]string{"apps/api/deployment.yaml": "a: 1\n"})
			w.slow = 15
		}
	}
	w.deployTag(w.target(nil), "2.9.0").works(t)
}

func TestOtherResources(t *testing.T) {
	t.Run("broken before", func(t *testing.T) {
		w := newWorld(t)
		w.health = "Degraded"
		w.argo()
		w.deployTag(w.target(nil), "2.9.0").works(t, "Application argocd/web is already Degraded, so whether this deploy is healthy is decided by Deployment/web alone")
	})
	t.Run("broken now", func(t *testing.T) {
		w := newWorld(t)
		w.step = func() { w.health = "Degraded" }
		w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "Deployment/web rolled out, but Application argocd/web is Degraded; look at its other resources")
	})
	t.Run("never ready", func(t *testing.T) {
		w := newWorld(t)
		n := 0
		w.step = func() {
			w.health = "Progressing"
			if n++; n%20 == 0 { // a bot must not keep the wait alive
				w.push("main", map[string]string{"apps/api/deployment.yaml": fmt.Sprintf("a: %d\n", n)})
			}
		}
		o := w.deployTag(w.target(nil), "2.9.0")
		o.fails(t, deployer.ErrUnhealthy, "Deployment/web rolled out, but Application argocd/web is Progressing")
		if d := time.Duration(w.steps) * poll; d < limit || d > limit+2*time.Minute {
			t.Errorf("gave up after %v", d)
		}
	})
}

// The change is in Git already when the command runs again. What the app was like before the change is known only as long as Argo CD has not begun with it.
func TestHealthWhenRunAgain(t *testing.T) {
	stopped := func(t *testing.T) (*world, *Target) {
		w := newWorld(t)
		target := w.target(nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.step = cancel
		if o := w.carry(ctx, w.plan(target, "2.9.0"), "2.9.0"); !errors.Is(o.err, context.Canceled) {
			t.Fatal(o.err)
		}
		w.step = nil
		return w, target
	}
	again := func(w *world, target *Target) outcome {
		o := w.deployTag(target, "2.9.0")
		if !o.plan.Empty() {
			t.Errorf("changes %v", o.plan.Changes)
		}
		return o
	}
	const notKnown = "whether that comes from this change is not known"
	for _, health := range []string{"Progressing", "Degraded"} {
		t.Run("broken by this change, "+health, func(t *testing.T) {
			w, target := stopped(t)
			w.health, w.app.Status.Health.Status = "Degraded", health // of a StatefulSet with the same image
			o := again(w, target)
			o.fails(t, deployer.ErrUnhealthy, "Deployment/web rolled out, but Application argocd/web is Degraded", "It was "+health+" at the start already; "+notKnown)
			has(t, o.text, "Application argocd/web is "+health+" now; this deploy counts as done only when it is Healthy")
			if strings.Contains(o.text, "alone") {
				t.Error(o.text)
			}

			// The rollout is over by now, and the answer is the same.
			again(w, target).fails(t, deployer.ErrUnhealthy, "Application argocd/web is Degraded", notKnown)
		})
	}
	t.Run("ready in the end", func(t *testing.T) {
		w, target := stopped(t)
		w.health, w.app.Status.Health.Status = "Progressing", "Progressing"
		n := 0
		w.step = func() {
			if n++; n == 40 {
				w.health = ""
			}
		}
		again(w, target).works(t)
		if n < 40 {
			t.Errorf("done after %d steps", n)
		}
	})
	t.Run("broken before", func(t *testing.T) {
		w := newWorld(t)
		w.health = "Degraded"
		w.argo()
		w.push("main", map[string]string{kustomizing: strings.ReplaceAll(w.host.file("main", kustomizing), "2.8.1", "2.9.0")}) // somebody merges
		again(w, w.target(nil)).works(t, "is already Degraded, so whether this deploy is healthy is decided by Deployment/web alone", "is not Healthy, and was not before: Degraded")
	})
}

// An app that is Progressing before the change is broken only if that does not come from the rollout before.
func TestProgressingBefore(t *testing.T) {
	t.Run("something else", func(t *testing.T) {
		w := newWorld(t)
		w.health = "Progressing"
		w.argo()
		w.deployTag(w.target(nil), "2.9.0").works(t, "is already Progressing", "was not before: Progressing")
	})
	t.Run("the rollout before", func(t *testing.T) {
		w := newWorld(t)
		w.deployments["web"].Status.AvailableReplicas = 0
		w.app.Status.Health.Status = "Progressing"
		w.step = func() { w.health = "Degraded" }
		o := w.deployTag(w.target(nil), "2.9.0")
		o.fails(t, deployer.ErrUnhealthy, "Application argocd/web is Degraded", "It was Progressing at the start already")
		has(t, o.text, "is Progressing now; this deploy counts as done only when it is Healthy")
	})
}

// Something in the cluster changes the Deployment again after each sync, so Argo CD syncs for ever. The image runs.
func TestNeverInSync(t *testing.T) {
	w := newWorld(t)
	w.differs = true
	w.argo()
	w.deployTag(w.target(nil), "2.9.0").works(t, "Argo CD still sees a difference to Git that is not the image")
}

// The sync has succeeded, and the pods take longer than the moment after which a sync that does not start is reported.
func TestNeverInSyncAndSlow(t *testing.T) {
	start := func(t *testing.T) *world {
		w := newWorld(t)
		w.differs, w.starting = true, 30
		w.argo()
		return w
	}
	const differs = "Argo CD still sees a difference to Git that is not the image"
	t.Run("without self-heal", func(t *testing.T) {
		w := start(t)
		w.heal = hang
		w.deployTag(w.target(nil), "2.9.0").works(t, "Deployment/web: 1 old replicas still running", differs)
	})
	t.Run("crash", func(t *testing.T) {
		w := start(t)
		w.heal, w.bad = hang, []string{image("2.9.0")}
		w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "Deployment/web: pod web-2-a: CrashLoopBackOff")
	})
	t.Run("a sync every few seconds", func(t *testing.T) {
		w := start(t)
		w.heal = 3
		w.deployTag(w.target(nil), "2.9.0").works(t, differs)
	})
	t.Run("degraded", func(t *testing.T) {
		w := start(t)
		w.heal = hang
		w.step = func() { w.health = "Degraded" }
		w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "Deployment/web rolled out, but Application argocd/web is Degraded")
	})
}

// An autoscaler and Argo CD change the replicas in turns, and something else never becomes ready.
func TestSpecChangesForEver(t *testing.T) {
	w := newWorld(t)
	w.step = func() {
		w.health = "Progressing"
		if w.steps%20 == 0 {
			w.deployments["web"].Generation++
		}
	}
	w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "Deployment/web rolled out, but Application argocd/web is Progressing")
	if d := time.Duration(w.steps) * poll; d > limit+2*time.Minute {
		t.Errorf("gave up after %v", d)
	}
}

func TestImageIgnored(t *testing.T) {
	w := newWorld(t)
	w.ignored = true
	o := w.deployTag(w.target(nil), "2.9.0")
	o.fails(t, deployer.ErrUnhealthy, "Deployment/web runs "+image("2.8.1")+": something else decides the image")
}

func TestReplaced(t *testing.T) {
	w := newWorld(t)
	w.step = func() {
		if w.steps == 2 {
			w.push("main", map[string]string{kustomizing: strings.ReplaceAll(w.host.file("main", kustomizing), "2.9.0", "3.0.0")})
			w.push("main", map[string]string{"apps/api/deployment.yaml": "a: 1\n"})
		}
	}
	target := w.target(nil)
	o := w.deployTag(target, "2.9.0")
	ours := w.server("rev-parse", "main~2")[:7]
	o.fails(t, deployer.ErrStale, "main now names "+image("3.0.0")+", seen at commit "+w.tip("main")[:7]+"; somebody changed it after commit "+ours)

	// The same when only waiting.
	w.step = nil
	p := w.plan(target, "3.0.0")
	w.push("main", map[string]string{kustomizing: strings.ReplaceAll(w.host.file("main", kustomizing), "3.0.0", "3.1.0")})
	w.carry(t.Context(), p, "3.0.0").fails(t, deployer.ErrStale, "somebody changed it after the plan was made")
}

// Somebody takes the Deployment out of Git.
func TestDeploymentTakenAway(t *testing.T) {
	w := newWorld(t)
	w.step = func() { w.app.Status.Resources = nil }
	w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrStale, "Application argocd/web does not have Deployment/web any more")
}

func TestArgoIsDown(t *testing.T) {
	w := newWorld(t)
	w.slow = hang
	target := w.target(nil)
	o := w.deployTag(target, "2.9.0")
	o.fails(t, deployer.ErrPending, "Argo CD has not looked at commit "+w.tip("main")[:7]+" for 10m0s; it deploys "+image("2.9.0")+" as soon as it runs again")
	if d := time.Duration(w.steps) * poll; d < limit || d > limit+time.Minute {
		t.Errorf("gave up after %v", d)
	}
	o = w.deployTag(target, "2.9.0")
	o.fails(t, deployer.ErrPending, "Argo CD has not looked at Git for 10m0s")
	if !o.plan.Empty() || w.commits() != 1 {
		t.Errorf("a second commit: %v", o.plan.Changes)
	}
}

// It would not deploy anything by itself when it runs again.
func TestArgoIsDownWithoutAutomatedSync(t *testing.T) {
	w := newWorld(t)
	w.automate(false)
	w.slow = hang
	o := w.deployTag(w.target(nil), "2.9.0")
	o.fails(t, deployer.ErrPending, "automated sync is off for Application argocd/web, so sync it in Argo CD when it runs again")
	if strings.Contains(o.err.Error(), "it deploys") {
		t.Error(o.err)
	}
}

// Argo CD stops in the middle. Nothing has failed.
func TestArgoStops(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	p := w.plan(target, "2.9.0")
	w.stale = w.tip("main")
	w.step = func() {
		if w.stale == "" {
			w.slow = hang
		}
	}
	w.carry(t.Context(), p, "2.9.0").fails(t, deployer.ErrPending, "Argo CD has not looked at commit")
}

// The sync of a bad release never ends, so a rollback cannot start.
func TestAnotherSyncInTheWay(t *testing.T) {
	w := newWorld(t)
	w.bad, w.stuck = []string{image("2.9.0")}, []string{image("2.9.0")}
	target := w.target(nil)
	o := w.deployTag(target, "2.9.0")
	bad := w.tip("main")[:7]
	o.fails(t, deployer.ErrUnhealthy, "CrashLoopBackOff", "Roll back or deploy a fix; Argo CD starts that only when its present sync ends, so terminate that one in Argo CD if it does not end")

	all, err := target.Releases(t.Context(), "web")
	if err != nil {
		t.Fatal(err)
	}
	p, err := target.PlanRollback(t.Context(), "web", all[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	has(t, strings.Join(p.Warnings, "\n"), "Argo CD is syncing commit "+bad, "waiting for completion of hook batch/Job/migrate [secret]", "terminate that sync")
	before := w.steps
	n := 0
	w.step = func() { // others commit all the time
		if n++; n%5 == 0 {
			w.push("main", map[string]string{"apps/api/deployment.yaml": fmt.Sprintf("a: %d\n", n)})
		}
	}
	o = w.carry(t.Context(), p, "2.8.1")
	o.fails(t, deployer.ErrPending, "Argo CD is syncing commit "+bad, "looks at this change when that ends; terminate that sync in Argo CD to go on now")
	if d := time.Duration(w.steps-before) * poll; d < broken || d > broken+20*time.Second {
		t.Errorf("gave up after %v", d)
	}

	// Somebody terminates it.
	w.stuck = nil
	w.app.Operation = nil
	w.app.Status.OperationState.Phase, w.app.Status.OperationState.Message = "Failed", "Operation terminated"
	w.carry(t.Context(), w.plan(target, "2.8.1"), "2.8.1").works(t)
	if w.commits() != 2 {
		t.Errorf("%d commits", w.commits())
	}
}

// A sync of our own commit that does not end is a failure, however often others commit.
func TestOwnSyncNeverEnds(t *testing.T) {
	w := newWorld(t)
	w.stuck = []string{image("2.9.0")}
	n := 0
	w.step = func() {
		if n++; n%20 == 0 {
			w.push("main", map[string]string{"apps/api/deployment.yaml": fmt.Sprintf("a: %d\n", n)})
		}
	}
	o := w.deployTag(w.target(nil), "2.9.0")
	o.fails(t, deployer.ErrUnhealthy, "no progress for 10m0s: Argo CD is syncing commit", "terminate that one in Argo CD")
	if d := time.Duration(w.steps) * poll; d > limit+2*time.Minute {
		t.Errorf("gave up after %v", d)
	}
}

// withWorker adds a Deployment that has the same image from the same place, and a CronJob.
func (w *world) withWorker() {
	w.push("main", map[string]string{
		kustomizing:            "resources: [web.yaml, worker.yaml, clean.yaml]\nimages:\n  - name: ghcr.io/acme/web\n    newTag: 2.8.1\n",
		"apps/web/worker.yaml": deployment("worker", "worker", web),
		"apps/web/clean.yaml":  "apiVersion: batch/v1\nkind: CronJob\nmetadata: {name: clean}\nspec: {jobTemplate: {spec: {template: {spec: {containers: [{name: clean, image: " + web + "}]}}}}}\n",
	})
	w.app.Status.Resources = append(w.app.Status.Resources, resource{Group: "batch", Kind: "CronJob", Namespace: "shop", Name: "clean", Status: "Synced"})
	w.deploy("worker", image("2.8.1"))
	w.compare(w.tip("main"), true)
}

func TestOtherDeployment(t *testing.T) {
	w := newWorld(t)
	w.withWorker()
	target := w.target(nil)
	o := w.deployTag(target, "2.9.0")
	o.works(t, "Deployment/worker and CronJob/clean use the same image and change too; whether CronJob/clean works with it is not checked", "Deployment/web: 1 of 1 replicas available; Deployment/worker: 1 of 1")

	w.bad = []string{"worker " + image("3.0.0")}
	w.deployTag(target, "3.0.0").fails(t, deployer.ErrUnhealthy, "Deployment/worker: pod worker-6-a: CrashLoopBackOff")

	// An app that was broken before does not hide it.
	w = newWorld(t)
	w.withWorker()
	w.health = "Degraded"
	w.argo()
	w.bad = []string{"worker " + image("2.9.0")}
	w.deployTag(w.target(nil), "2.9.0").fails(t, deployer.ErrUnhealthy, "Deployment/worker: pod worker-")
}

func TestCancel(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	p := w.plan(target, "2.9.0")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if o := w.carry(ctx, p, "2.9.0"); !errors.Is(o.err, context.Canceled) || len(o.done) > 0 || w.commits() != 0 {
		t.Fatalf("%v, done %v, %d commits", o.err, o.done, w.commits())
	}

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	w.step = cancel
	o := w.carry(ctx, w.plan(target, "2.9.0"), "2.9.0")
	var failed *deployer.ApplyError
	if !errors.Is(o.err, context.Canceled) || !errors.As(o.err, &failed) || len(failed.Done) != 2 || w.commits() != 1 {
		t.Fatalf("%v, %d commits", o.err, w.commits())
	}

	w.step = nil
	w.app.Operation = nil
	p = w.plan(target, "2.9.0")
	if !p.Empty() {
		t.Fatalf("changes %v", p.Changes)
	}
	has(t, strings.Join(p.Warnings, "\n"), "Git already names "+image("2.9.0")+"; the cluster still runs "+image("2.8.1"))
	w.carry(t.Context(), p, "2.9.0").works(t)
	if w.commits() != 1 {
		t.Errorf("%d commits", w.commits())
	}
}

func TestPush(t *testing.T) {
	start := func(t *testing.T) (*world, *Target) {
		w := newWorld(t)
		w.inPath("git")
		return w, w.target(nil)
	}
	t.Run("another file", func(t *testing.T) {
		w, target := start(t)
		w.faster(map[string]string{"apps/api/deployment.yaml": "a: 1\n"})
		w.deployTag(target, "2.9.0").works(t)
		if w.commits() != 1 || w.host.file("main", "apps/api/deployment.yaml") != "a: 1\n" {
			t.Errorf("%d commits", w.commits())
		}
	})
	t.Run("the same file beside it", func(t *testing.T) {
		w, target := start(t)
		w.faster(map[string]string{kustomizing: "# hello\n" + w.host.file("main", kustomizing)})
		w.deployTag(target, "2.9.0").works(t)
		if got := w.host.file("main", kustomizing); !strings.HasPrefix(got, "# hello\n") || !strings.Contains(got, "2.9.0") {
			t.Error(got)
		}
	})
	t.Run("the same image", func(t *testing.T) {
		w, target := start(t)
		w.faster(map[string]string{kustomizing: strings.ReplaceAll(w.host.file("main", kustomizing), "2.8.1", "2.8.2")})
		w.deployTag(target, "2.9.0").fails(t, deployer.ErrStale, "somebody changed the same image on main")
		if w.commits() != 0 {
			t.Error("somebody's deploy was overwritten")
		}
	})
	t.Run("the same change", func(t *testing.T) {
		w, target := start(t)
		w.faster(map[string]string{kustomizing: strings.ReplaceAll(w.host.file("main", kustomizing), "2.8.1", "2.9.0")})
		w.deployTag(target, "2.9.0").works(t)
		if w.commits() != 0 {
			t.Error("a commit for nothing")
		}
	})
	for _, name := range []string{"loses the answer", "loses the report"} {
		t.Run(name, func(t *testing.T) {
			w, target := start(t)
			t.Setenv(faultName, name)
			if o := w.deployTag(target, "2.9.0"); o.err != nil || len(o.done) != 2 || w.commits() != 1 {
				t.Errorf("%v, done %v, %d commits", o.err, o.done, w.commits())
			}
		})
	}
	t.Run("server goes away", func(t *testing.T) {
		w, target := start(t)
		p := w.plan(target, "2.9.0")
		t.Setenv(faultName, "server goes away")
		o := w.carry(t.Context(), p, "2.9.0")
		if o.err == nil || errors.Is(o.err, deployer.ErrPending) || len(o.done) > 0 {
			t.Fatal(o.err)
		}
		has(t, o.err.Error(), "may be on main; do the same again to find out")
	})
	t.Run("cancel during the push", func(t *testing.T) {
		w, target := start(t)
		p := w.plan(target, "2.9.0")
		t.Setenv(faultName, "stops after the push")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			for !strings.Contains(w.logged(), "push\n") && t.Context().Err() == nil {
				time.Sleep(20 * time.Millisecond)
			}
			cancel()
		}()
		o := w.carry(ctx, p, "2.9.0")
		if !errors.Is(o.err, context.Canceled) || len(o.done) != 2 || w.commits() != 1 {
			t.Fatalf("%v, done %v, %d commits", o.err, o.done, w.commits())
		}
		t.Setenv(faultName, "")
		if p := w.plan(target, "2.9.0"); !p.Empty() {
			t.Errorf("a second commit: %v", p.Changes)
		}
	})
	t.Run("protected", func(t *testing.T) {
		w, target := start(t)
		w.refuses("protected branch \x1b[2K")
		o := w.deployTag(target, "2.9.0")
		if o.err == nil || len(o.done) > 0 || w.steps > 0 {
			t.Fatalf("%v, done %v, %d steps", o.err, o.done, w.steps)
		}
		has(t, o.err.Error(), "set pullRequest: true")
	})
}

func TestStalePlan(t *testing.T) {
	w := newWorld(t)
	target := w.target(nil)
	p := w.plan(target, "2.9.0")
	w.app.Spec.Source.Path = "apps/other"
	w.carry(t.Context(), p, "2.9.0").fails(t, deployer.ErrStale, "the source of Application argocd/web was changed")
	w.app.Spec.Source.Path = "apps/web"
	p = w.plan(target, "2.9.0")
	w.app.Metadata.UID = "another"
	w.carry(t.Context(), p, "2.9.0").fails(t, deployer.ErrStale, "made again")
	p = w.plan(target, "2.9.0")
	w.app.Metadata.DeletionTimestamp = new(metav1.Now())
	w.carry(t.Context(), p, "2.9.0").fails(t, deployer.ErrStale, "was deleted")
	if w.commits() != 0 {
		t.Error("an outdated plan made a commit")
	}
}

func TestPullRequestMode(t *testing.T) {
	w := newWorld(t)
	w.inPath("gh")
	t.Setenv(ghState, t.TempDir())
	target := w.target(func(c *Config) { c.PullRequest, c.Repository = true, githubAddress })
	w.app.Spec.Source.RepoURL = "https://github.com/acme/deploy.git"
	p := w.plan(target, "2.9.0")
	if len(p.Changes) != 3 || !strings.HasPrefix(p.Changes[1].Resource, "Commit/nsgo-deployer/web-") || p.Changes[2].Resource != "PullRequest/main" {
		t.Fatalf("%+v", p.Changes)
	}
	before := w.tip("main")
	o := w.carry(t.Context(), p, "2.9.0")
	o.fails(t, deployer.ErrPending, "pull request https://github.com/acme/deploy/pull/7 waits to be merged")
	if len(o.done) != 3 || w.tip("main") != before || w.steps > 0 {
		t.Errorf("done %v after %d steps", o.done, w.steps)
	}
	branch := strings.TrimPrefix(p.Changes[1].Resource, "Commit/")

	w.push("main", map[string]string{"apps/api/deployment.yaml": "a: 1\n"})
	o = w.deployTag(target, "2.9.0")
	o.fails(t, deployer.ErrPending, "pull/7 waits to be merged")
	if !o.plan.Empty() || strings.Contains(w.logged()[strings.Index(w.logged(), "pr create")+9:], "pr create") {
		t.Errorf("a second pull request: %v", o.plan.Changes)
	}

	// It is merged.
	w.push("main", map[string]string{kustomizing: w.host.file(branch, kustomizing)})
	o = w.deployTag(target, "2.9.0")
	o.works(t)
	if !o.plan.Empty() {
		t.Errorf("changes %v", o.plan.Changes)
	}
}

func TestPullRequestNotMade(t *testing.T) {
	w := newWorld(t)
	o := w.deployTag(w.target(func(c *Config) { c.PullRequest = true }), "2.9.0")
	o.fails(t, deployer.ErrPending, "is pushed; open a pull request for it")
	if len(o.done) != 2 {
		t.Errorf("done %v, but there is no pull request", o.done)
	}
}

// The connection breaks after the newest commit is known and before its files are here. Nobody changed anything.
func TestFilesDoNotArrive(t *testing.T) {
	const says = "Operation timed out"
	w := newWorld(t)
	w.inPath("git")
	target := w.target(nil)
	p := w.plan(target, "2.9.0")
	t.Setenv(faultName, "files do not arrive")
	o := w.carry(t.Context(), p, "2.9.0")
	if o.err == nil || errors.Is(o.err, deployer.ErrStale) || !strings.Contains(o.err.Error(), says) || strings.Contains(o.err.Error(), "has changed") {
		t.Errorf("apply: %v", o.err)
	}
	if got := w.refused(target); !strings.Contains(got, says) || strings.Contains(got, "do not explain") {
		t.Errorf("plan: %s", got)
	}
}

// The user stops while git pushes, and the commit cannot be seen on the server. That has to be read, also by a program that leaves out what a plain cancellation says.
func TestStopDuringThePush(t *testing.T) {
	w := newWorld(t)
	w.inPath("git")
	p := w.plan(w.target(nil), "2.9.0")
	t.Setenv(faultName, "stops before the push")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for !strings.Contains(w.logged(), "push\n") && t.Context().Err() == nil {
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	o := w.carry(ctx, p, "2.9.0")
	if o.err == nil || errors.Is(o.err, context.Canceled) || !strings.Contains(o.err.Error(), " may be on main; do the same again to find out") {
		t.Error(o.err)
	}
}

// Whoever ends the program while it waits must find no clone of the repository later.
func TestNoCloneDuringTheWait(t *testing.T) {
	w := newWorld(t)
	w.step = func() {
		if left, err := os.ReadDir(w.tmp); err != nil || len(left) > 0 {
			t.Errorf("in the temporary folder: %v %v", left, err)
		}
	}
	w.deployTag(w.target(nil), "2.9.0").works(t)
	if w.steps == 0 {
		t.Error("nothing was waited for")
	}
}
