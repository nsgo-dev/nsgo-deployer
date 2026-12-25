package main

import (
	"os"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo-deployer"
)

func page(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../docs/public/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// The sample plan has to look like a real one, or a person looks for the warnings in the wrong place.
func TestSampleOfArgoCD(t *testing.T) {
	const image = "ghcr.io/acme/web:2.9.0"
	var out strings.Builder
	command{out: &out}.show(deployer.NewPlan([]deployer.Change{
		{Action: deployer.Update, Resource: "File/apps/web/kustomization.yaml", Fields: []deployer.FieldChange{{Path: "images[ghcr.io/acme/web].newTag", Old: "2.8.1", New: "2.9.0"}}},
		{Action: deployer.Create, Resource: "Commit/main", Fields: []deployer.FieldChange{{Path: "repository", New: "git@github.com:acme/deploy.git"}, {Path: "author", New: "Ann <ann@example.com>"}, {Path: "signed", New: "no"}, {Path: "message", New: "Deploy web 2.9.0"}}},
	}, []string{image + " is a tag, and a tag can move; use a digest to always get the same image"}, nil), "Argo CD application argocd/web, Kubernetes context prod at https://prod.example.com, repository github.com/acme/deploy")
	for _, lang := range []string{"en", "zh"} {
		if !strings.Contains(page(t, lang+"/argo-cd.md"), "```text\n"+out.String()+"```\n") {
			t.Errorf("%s: the page does not have\n%s", lang, out.String())
		}
	}
}

// What a page advises has a condition, which has to stand in the same paragraph.
func TestConditionsInTheDocs(t *testing.T) {
	for _, lang := range []string{"en", "zh"} {
		for _, c := range []struct{ page, about, condition string }{
			{"argo-cd.md", "hasconfig:remote", "git 2.36"},
			{"desktop-app.md", map[string]string{"en": "**Roll back to the last healthy release**", "zh": "**\u56de\u6eda\u5230\u4e0a\u4e00\u4e2a\u5065\u5eb7\u7248\u672c**"}[lang], "Argo CD"},
		} {
			found := false
			for line := range strings.Lines(page(t, lang+"/"+c.page)) {
				if strings.Contains(line, c.about) {
					found = true
					if !strings.Contains(line, c.condition) {
						t.Errorf("%s/%s does not name %s in: %s", lang, c.page, c.condition, line)
					}
				}
			}
			if !found {
				t.Errorf("%s/%s says nothing about %s", lang, c.page, c.about)
			}
		}
	}
}
