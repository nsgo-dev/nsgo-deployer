package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

const usage = `Usage: nsgo-deploy <command> [flags] <target>

Commands:
  plan       show what would change, and change nothing
  apply      show the plan, ask, then deploy and wait until healthy
  status     show what is running
  releases   list releases, newest first
  rollback   go back to an earlier release: nsgo-deploy rollback <target> [release];
             without a name, to the last one known to be healthy
  logs       print logs; -follow keeps going
  destroy    remove the app; on Fly.io and Railway also what others added to it; not possible with Argo CD
  targets    list the targets in the project file
  version    print the version of this tool

Exit codes:
  0  done
  1  it failed, or you did not confirm
  2  wrong command, flag or argument
  3  the change is made but not deployed yet; it waits, for example for a pull request to be merged

Flags:
`

// version is set by a release build.
var version string

// versionOf is the release, or for a copy made by go install the module's version.
func versionOf() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(unknown)"
}

// errUsage asks main for exit code 2. The message is already printed.
var errUsage = errors.New("usage")

// errPending asks main for exit code 3. The reason is already printed.
var errPending = errors.New("pending")

// project is what the commands need from a project file.
type targets interface {
	Targets() []string
	// Open returns the target called name and the app as it should run there. adopt names an app that may be taken over there, and is empty if none may.
	Open(name, adopt string) (deployer.Target, deployer.App, error)
	// Destination says in words where the opened target called name deploys to.
	Destination(name string, opened deployer.Target) string
}

type command struct {
	in   io.Reader
	out  io.Writer
	err  io.Writer
	tty  bool // in is a person who can answer a question
	load func(file string) (targets, error)

	hidden *redact.Redactor // the values of the app's secrets, set once a target is open
}

func (c command) run(ctx context.Context, args []string) (err error) {
	flags := flag.NewFlagSet("nsgo-deploy", flag.ContinueOnError)
	flags.SetOutput(c.err)
	var (
		file   = flags.String("f", "nsgo-deployer.yaml", "project `file`")
		image  = flags.String("image", "", "deploy this `image` instead of the one in the project file")
		adopt  = flags.String("adopt", "", "with plan and apply: take over the `app` of this name, which something else created")
		yes    = flags.Bool("yes", false, "do not ask before changing anything")
		follow = flags.Bool("follow", false, "keep printing new log lines")
		since  = flags.Duration("since", 0, "only logs newer than this `duration`, such as 10m")
	)
	flags.Usage = func() {
		fmt.Fprint(c.err, usage)
		flags.PrintDefaults()
	}
	if len(args) == 0 {
		flags.Usage()
		return errUsage
	}
	verb := args[0]
	// Flags may come before or after the target, because "apply prod -yes" is what people type.
	var pos []string
	for rest := args[1:]; ; {
		if err := flags.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return errUsage
		}
		if flags.NArg() == 0 {
			break
		}
		pos, rest = append(pos, flags.Arg(0)), flags.Args()[1:]
	}
	if slices.Contains([]string{"help", "-h", "-help", "--help"}, verb) {
		flags.Usage()
		return nil
	}
	if slices.Contains([]string{"version", "-version", "--version"}, verb) {
		c.println("nsgo-deploy", versionOf())
		return nil
	}
	want := 1
	switch verb {
	case "targets":
		want = 0
	case "rollback":
		want = max(1, min(2, len(pos)))
	case "plan", "apply", "status", "releases", "logs", "destroy":
	default:
		fmt.Fprintf(c.err, "unknown command %q\n\n", verb)
		flags.Usage()
		return errUsage
	}
	if len(pos) != want {
		fmt.Fprintf(c.err, "%s takes %d argument(s), got %d\n\n", verb, want, len(pos))
		flags.Usage()
		return errUsage
	}

	// A script passes an empty image when the step that built it gave none. The one in the file may be older than what is running.
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if given["image"] && *image == "" {
		fmt.Fprintln(c.err, "-image is empty: name an image, or leave the flag out to deploy the one in the project file")
		return errUsage
	}
	// With destroy it would delete what others made, and nothing else needs it.
	if given["adopt"] && verb != "plan" && verb != "apply" {
		fmt.Fprintf(c.err, "-adopt works only with plan and apply, not with %s\n", verb)
		return errUsage
	}
	if given["adopt"] && *adopt == "" {
		fmt.Fprintln(c.err, "-adopt is empty: name the app to take over, or leave the flag out")
		return errUsage
	}

	p, err := c.load(*file)
	if err != nil {
		return err
	}
	if verb == "targets" {
		for _, name := range p.Targets() {
			c.println(name)
		}
		return nil
	}
	target, app, err := p.Open(pos[0], *adopt)
	if err != nil {
		return err
	}
	// Fly gives no secret value back and Railway no sealed one, so their targets cannot mask what the app prints, and a failed deploy quotes its last lines. The values set here are known.
	var secrets []string
	for _, s := range app.Secrets {
		if v, ok := s.Reveal(); ok {
			secrets = append(secrets, v)
		}
	}
	c.hidden = redact.New(secrets...)
	defer func() { err = c.hidden.Error(err) }()
	destination := p.Destination(pos[0], target)
	if *image != "" {
		app.Image = *image
	}

	switch verb {
	case "plan":
		plan, err := target.Plan(ctx, app)
		if err != nil {
			return howToAdopt(err, app.Name)
		}
		c.show(plan, destination)
		return nil
	case "apply":
		plan, err := target.Plan(ctx, app)
		return c.apply(ctx, plan, howToAdopt(err, app.Name), destination, *yes, "Changes already made stay, and the platform may go on with the rollout; run the same command again to complete it", "")
	case "rollback":
		release, pending := "", ""
		if len(pos) == 2 {
			release = pos[1]
		} else if release, err = lastHealthy(ctx, target, app.Name); err != nil {
			return err
		} else {
			pending = "To wait for it, run rollback again and name release " + release
		}
		plan, err := target.PlanRollback(ctx, app.Name, release)
		// Without a name, the next rollback could go back one release further.
		return c.apply(ctx, plan, err, destination, *yes, "Changes already made stay, and the platform may go on with the rollout; run rollback again and name release "+release+" to complete it", pending)
	case "destroy":
		plan, err := target.PlanDestroy(ctx, app.Name)
		return c.apply(ctx, plan, err, destination, *yes, "Part of it may be gone already; run the same command again to remove the rest", "")
	case "status":
		return c.status(ctx, target, app.Name)
	case "releases":
		return c.releases(ctx, target, app.Name)
	default:
		opts := deployer.LogOptions{Follow: *follow}
		if *since > 0 {
			opts.Since = time.Now().Add(-*since)
		}
		for line, err := range target.Logs(ctx, app.Name, opts) {
			if err != nil {
				return err
			}
			c.println(line.Instance, printable.LogLine(c.hidden.String(line.Text)))
		}
		return nil
	}
}

// howToAdopt adds the flag to an error that says that something else created the app, unless the flag would not help.
func howToAdopt(err error, app string) error {
	if errors.Is(err, deployer.ErrAdoptable) {
		return fmt.Errorf("%w\nTo take it over, add -adopt %s, and read the plan before you apply it", err, app)
	}
	return err
}

// lastHealthy picks the release a person means by "go back": the newest one that worked before the current one. If a newer one failed and the current one still serves, it is the current one.
func lastHealthy(ctx context.Context, target deployer.Target, app string) (string, error) {
	releases, err := target.Releases(ctx, app)
	if err != nil {
		return "", err
	}
	current := slices.IndexFunc(releases, func(r deployer.Release) bool { return r.Current })
	from := current + 1
	if current >= 0 { // the newer one may not be in the list, as when Argo CD could not deploy it
		status, err := target.Status(ctx, app)
		if err != nil {
			return "", err
		}
		if status.NewerFailed {
			from = current
		}
	}
	const shown = 5
	var newest []string
	for _, r := range releases[from:] {
		if r.NoRollback != "" {
			continue
		}
		if r.Healthy {
			return r.ID, nil
		}
		if len(newest) < shown {
			newest = append(newest, "\n  "+printable.Text(fmt.Sprintf("%s  %s  %s", r.ID, r.Time.Local().Format(time.DateTime), r.Image), ""))
		}
	}
	if len(newest) == 0 {
		return "", errors.New("no earlier release to go back to; run releases to see what there is")
	}
	return "", fmt.Errorf("no earlier release is known to be healthy; run rollback again and name one, such as:%s", strings.Join(newest, ""))
}

// println prints one line. Its parts come from project files, platforms and running apps, so anything that could move the cursor, start a new line or reorder text is shown as an escape. Otherwise a value could hide the part of a plan a person is about to approve.
func (c command) println(parts ...string) {
	fmt.Fprintln(c.out, printable.Text(strings.Join(parts, " "), "\t"))
}

func (c command) show(plan *deployer.Plan, destination string) {
	c.println("target:", destination)
	for _, w := range plan.Warnings {
		c.println("warning:", c.hidden.String(w))
	}
	if plan.Empty() {
		fmt.Fprintln(c.out, "Nothing to change.")
		return
	}
	for _, change := range plan.Changes {
		c.println(string(change.Action), change.Resource)
		for _, f := range change.Fields {
			line := "  " + f.Path + ": "
			switch {
			case f.Old == "":
				line += f.New
			case f.New == "":
				line += f.Old + " -> (removed)"
			default:
				line += f.Old + " -> " + f.New
			}
			if f.Drift {
				line += "  (changed outside nsgo-deploy)"
			}
			c.println(line)
		}
	}
}

// apply shows a plan, asks, and carries it out. interrupted says how to go on after an interrupt, and pending after a deploy that waits for something, unless that is the same command.
func (c command) apply(ctx context.Context, plan *deployer.Plan, err error, destination string, yes bool, interrupted, pending string) error {
	if err != nil {
		return err
	}
	c.show(plan, destination)
	if !plan.Empty() && !yes {
		if !c.tty {
			return errors.New("nothing was changed: pass -yes to apply without a terminal")
		}
		fmt.Fprint(c.out, "\nApply these changes? [y/N] ")
		// The answer is read aside, because an interrupt does not end a read.
		answered := make(chan string, 1)
		go func() {
			answer, _ := bufio.NewReader(c.in).ReadString('\n')
			answered <- answer
		}()
		var answer string
		select {
		case <-ctx.Done():
			return errors.New("interrupted: nothing was changed")
		case answer = <-answered:
		}
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			return errors.New("nothing was changed")
		}
	}
	err = plan.Apply(ctx, func(e deployer.Event) {
		if e.Message == "" && e.Undone && e.Change >= 0 && e.Change < len(plan.Changes) {
			// The line that said it was done is still on the screen.
			change := plan.Changes[e.Change]
			e.Message = "undone: " + string(change.Action) + " " + change.Resource
		}
		if e.Message != "" {
			c.println(c.hidden.String(e.Message))
		}
	})
	switch {
	case errors.Is(err, deployer.ErrPending):
		// Apply puts the changes it made around the reason. They are on the screen already.
		reason := strings.TrimSuffix(errors.Unwrap(err).Error(), ": "+deployer.ErrPending.Error())
		fmt.Fprintln(c.out, "Not deployed yet:", printable.Text(c.hidden.String(reason), "\n\t"))
		if pending != "" {
			c.println(pending)
		}
		return errPending
	case errors.Is(err, deployer.ErrStale):
		return fmt.Errorf("%w\nRun the command again to see the new plan", err)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w\n%s", err, interrupted)
	case err != nil:
		return err
	}
	fmt.Fprintln(c.out, "Done.")
	return nil
}

func (c command) status(ctx context.Context, target deployer.Target, app string) error {
	s, err := target.Status(ctx, app)
	if err != nil {
		return err
	}
	if s.State == deployer.Absent {
		c.println(app+":", string(s.State))
		return nil
	}
	c.println(fmt.Sprintf("%s: %s, %d of %d ready", app, s.State, s.Ready, s.Wanted))
	c.println("image   ", s.Image)
	c.println("release ", s.Release)
	for _, u := range s.URLs {
		c.println("url     ", u)
	}
	for _, p := range s.Problems {
		c.println("problem ", c.hidden.String(p))
	}
	return nil
}

func (c command) releases(ctx context.Context, target deployer.Target, app string) error {
	releases, err := target.Releases(ctx, app)
	if err != nil {
		return err
	}
	for _, r := range releases {
		mark, note := " ", ""
		if r.Current {
			mark = "*"
		}
		if r.Healthy {
			note = "healthy"
		}
		if r.NoRollback != "" {
			note = strings.TrimSpace(note + "  no rollback: " + r.NoRollback)
		}
		c.println(fmt.Sprintf("%s %s  %s  %s  %s", mark, r.ID, r.Time.Local().Format(time.DateTime), r.Image, note))
	}
	return nil
}
