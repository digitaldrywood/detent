package landing_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestPublicationReconciliationBeforeForgeRead(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		remote      string
		external    bool
		wantEffects []string
	}{
		{name: "intended SHA records publication before unavailable PR read", remote: "intended", wantEffects: []string{"git_push:confirmed"}},
		{name: "absent branch permits reconciliation despite recorded old head"},
		{name: "absent retained PR branch permits uncertain publication reconciliation", external: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			repository := "https://github.com/example/repo"
			testenv.UseGitHubFixtureRemote(t, f.source, f.remote, repository)
			if test.remote == "intended" {
				gitfixture.Git(t, f.info.Path, "push", "origin", f.head+":refs/heads/"+f.info.Branch)
			}
			before := gitfixture.Git(t, f.remote, "for-each-ref", "--format=%(refname) %(objectname)")
			lookupErr := errors.New("PR lookup unavailable")
			reads := 0
			client, err := github.NewClient(github.ClientConfig{TokenSource: github.StaticTokenSource("test-publication"), DisableConditionalRequests: true, HTTPClient: landingHTTPClient(func(*http.Request) (*http.Response, error) {
				reads++
				return nil, lookupErr
			})})
			if err != nil {
				t.Fatal(err)
			}
			var effects []string
			opts := workspace.LandOptions{
				Repository:              repository,
				PublicationRepository:   f.remote,
				TargetBranch:            "main",
				HeadSHA:                 f.head,
				GitHubClient:            client,
				UnresolvedEffect:        true,
				ExpectedPublicationHead: f.remoteMain(t),
				Authorize:               func(context.Context) error { return nil },
				PublicationEffect: func(_ context.Context, kind, state string, _ workspace.GitHubPublication) error {
					effects = append(effects, kind+":"+state)
					return nil
				},
			}
			if test.external {
				opts.External = &tracker.ChangeExternalReference{Provider: "github", ID: "7", URL: repository + "/pull/7"}
				opts.ExternalHeadSHA = opts.ExpectedPublicationHead
			}
			_, err = f.backend.PrepareGitHubPublication(t.Context(), f.info, f.issue, opts)
			if !errors.Is(err, lookupErr) || reads != 1 || !reflect.DeepEqual(effects, test.wantEffects) {
				t.Fatalf("reconciliation lost remote evidence: effects=%v reads=%d error=%v", effects, reads, err)
			}
			if after := gitfixture.Git(t, f.remote, "for-each-ref", "--format=%(refname) %(objectname)"); after != before {
				t.Fatal("reconciliation changed remote refs before forge evidence was available")
			}
		})
	}
}
