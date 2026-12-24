package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

const usage = `Usage: nsgo-deploy <command> [flags] <target>

Commands:
  plan       show what would change, and change nothing
  apply      show the plan, ask, then deploy and wait until healthy
  status     show what is running
  releases   list releases, newest first
  rollback   go back to an earlier release: nsgo-deploy rollback <target> [release]
  logs       print logs; -follow keeps going
  destroy    remove everything this tool created for the app
  targets    list the targets in the project file

Flags:
`

// errUsage asks main for exit code 2. The message is already printed.
var errUsage = errors.New("usage")

// project is what the commands need from a project file.
type project interface {
	Targets() []string
	// Open returns the target called name and the app as it should run there.
	Open(name string) (deployer.Target, deployer.App, error)
}

type command struct {
	in   io.Reader
	out  io.Writer
	err  io.Writer
	tty  bool // in is a person who can answer a question
	load func(file string) (project, error)
}

func (c command) run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("nsgo-deploy", flag.ContinueOnError)
	flags.SetOutput(c.err)
	var (
		file   = flags.String("f", "nsgo-deployer.yaml", "project `file`")
		image  = flags.String("image", "", "deploy this `image` instead of the one in the project file")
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

	p, err := c.load(*file)
	if err != nil {
		return err
	}
	if verb == "targets" {
		for _, name := range p.Targets() {
			fmt.Fprintln(c.out, name)
		}
		return nil
	}
	target, app, err := p.Open(pos[0])
	if err != nil {
		return err
	}
	if *image != "" {
		app.Image = *image
	}

	switch verb {
	case "plan":
		plan, err := target.Plan(ctx, app)
		if err != nil {
			return err
		}
		c.show(plan)
		return nil
	case "apply":
		plan, err := target.Plan(ctx, app)
		return c.apply(ctx, plan, err, *yes)
	case "rollback":
		release := ""
		if len(pos) == 2 {
			release = pos[1]
		} else if release, err = lastHealthy(ctx, target, app.Name); err != nil {
			return err
		}
		plan, err := target.PlanRollback(ctx, app.Name, release)
		return c.apply(ctx, plan, err, *yes)
	case "destroy":
		plan, err := target.PlanDestroy(ctx, app.Name)
		return c.apply(ctx, plan, err, *yes)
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
			fmt.Fprintf(c.out, "%s %s\n", line.Instance, line.Text)
		}
		return nil
	}
}

// lastHealthy picks the release a person means by "go back": the newest one that worked before the current one.
func lastHealthy(ctx context.Context, target deployer.Target, app string) (string, error) {
	releases, err := target.Releases(ctx, app)
	if err != nil {
		return "", err
	}
	current := slices.IndexFunc(releases, func(r deployer.Release) bool { return r.Current })
	for _, r := range releases[current+1:] {
		if r.Healthy && r.NoRollback == "" {
			return r.ID, nil
		}
	}
	return "", errors.New("no earlier healthy release to go back to; run releases to see what there is and name one")
}

func (c command) show(plan *deployer.Plan) {
	for _, w := range plan.Warnings {
		fmt.Fprintln(c.out, "warning:", w)
	}
	if plan.Empty() {
		fmt.Fprintln(c.out, "Nothing to change.")
		return
	}
	for _, change := range plan.Changes {
		fmt.Fprintln(c.out, change.Action, change.Resource)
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
			fmt.Fprintln(c.out, line)
		}
	}
}

func (c command) apply(ctx context.Context, plan *deployer.Plan, err error, yes bool) error {
	if err != nil {
		return err
	}
	c.show(plan)
	if !plan.Empty() && !yes {
		if !c.tty {
			return errors.New("nothing was changed: pass -yes to apply without a terminal")
		}
		fmt.Fprint(c.out, "\nApply these changes? [y/N] ")
		answer, _ := bufio.NewReader(c.in).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			return errors.New("nothing was changed")
		}
	}
	err = plan.Apply(ctx, func(e deployer.Event) {
		if e.Message != "" {
			fmt.Fprintln(c.out, e.Message)
		}
	})
	switch {
	case errors.Is(err, deployer.ErrStale):
		return fmt.Errorf("%w\nRun the command again to see the new plan", err)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w\nA rollout that already started keeps running; run apply again to wait for it", err)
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
	fmt.Fprintf(c.out, "%s: %s", app, s.State)
	if s.State == deployer.Absent {
		fmt.Fprintln(c.out)
		return nil
	}
	fmt.Fprintf(c.out, ", %d of %d ready\nimage    %s\nrelease  %s\n", s.Ready, s.Wanted, s.Image, s.Release)
	for _, u := range s.URLs {
		fmt.Fprintln(c.out, "url     ", u)
	}
	for _, p := range s.Problems {
		fmt.Fprintln(c.out, "problem ", p)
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
		fmt.Fprintf(c.out, "%s %s  %s  %s  %s\n", mark, r.ID, r.Time.Local().Format(time.DateTime), r.Image, note)
	}
	return nil
}
