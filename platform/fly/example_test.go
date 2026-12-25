package fly_test

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/platform/fly"
)

func Example() {
	ctx := context.Background()
	target, err := fly.New(fly.Config{Token: deployer.NewSecret(os.Getenv("FLY_API_TOKEN")), Org: "acme", Region: "nrt"})
	if err != nil {
		log.Fatal(err)
	}
	plan, err := target.Plan(ctx, deployer.App{
		Name:       "web",
		Image:      "ghcr.io/acme/web:2.9.0",
		Port:       8080,
		HealthPath: "/healthz",
		Secrets:    map[string]deployer.Secret{"DATABASE_URL": deployer.NewSecret(os.Getenv("DATABASE_URL"))},
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, c := range plan.Changes {
		fmt.Println(c.Action, c.Resource)
	}
	if err := plan.Apply(ctx, func(e deployer.Event) { fmt.Println(e.Message) }); err != nil {
		log.Fatal(err)
	}
}
