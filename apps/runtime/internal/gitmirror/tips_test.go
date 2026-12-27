package gitmirror

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rewrittenHistory replaces one file in every commit, so the whole history is
// several times the size of its newest commit.
func rewrittenHistory(o *origin) (tip string) {
	for range 8 {
		tip = o.commit(map[string]int{"src/large.txt": 64 << 10})
	}
	return tip
}

func (g *guest) finish(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := g.service.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func seedRefs(t *testing.T, o *origin, seed []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seed.bundle")
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	return runGit(t, o.env, o.bare, "bundle", "list-heads", path)
}

// Importing a seed takes time in proportion to its history, and a depth-1
// checkout uses none of it. So the seed such a job saves holds branch tips
// only, whether it starts cold or replaces an old seed with whole history.
func TestADepthLimitedJobSavesASeedWithoutHistory(t *testing.T) {
	gitPath := requireGit(t)
	fake := newFakeGitHub(t, gitPath)
	repo := fake.newRepository(t, "acme/app")
	sha := rewrittenHistory(repo)
	runGit(t, repo.env, repo.work, "push", "--quiet", "origin", "HEAD~3:refs/heads/older")
	whole := repo.seedBundle()

	for name, seeds := range map[string]*memorySeeds{
		"cold":     {repository: "acme/app", writable: true},
		"old seed": {repository: "acme/app", writable: true, seed: whole, created: time.Now().Add(-48 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			g := startGuest(t, fake, seeds)
			path, err := g.checkout(t, "acme/app", sha, goodToken)
			if err != nil {
				t.Fatal(err)
			}
			assertCheckedOut(t, g.env, path, sha, repo)
			g.finish(t)

			seed, _, saves := seeds.snapshot()
			if saves != 1 {
				t.Fatalf("saved %d seeds, want one", saves)
			}
			// Two branch tips of the eight commits.
			if len(seed) > len(whole)/3 {
				t.Fatalf("the seed is %d bytes against %d with whole history", len(seed), len(whole))
			}
			refs := seedRefs(t, repo, seed)
			if !strings.Contains(refs, tipsPrefix+"main") || !strings.Contains(refs, tipsPrefix+"older") ||
				strings.Contains(refs, "refs/heads/") {
				t.Fatalf("the seed names %q, want the tips of both branches", refs)
			}
		})
	}
}

// A job that fetched whole history can use a seed that holds it.
func TestAWholeHistoryJobSavesASeedWithHistory(t *testing.T) {
	gitPath := requireGit(t)
	fake := newFakeGitHub(t, gitPath)
	repo := fake.newRepository(t, "acme/app")
	rewrittenHistory(repo)
	seeds := &memorySeeds{repository: "acme/app", writable: true}

	g := startGuest(t, fake, seeds)
	runGit(t, g.env, g.emptyClone(t, "acme/app"), "fetch", "--quiet", "origin", "+refs/heads/*:refs/remotes/origin/*")
	g.finish(t)

	seed, _, saves := seeds.snapshot()
	if saves != 1 || !strings.Contains(seedRefs(t, repo, seed), "refs/heads/main") || len(seed) < len(repo.seedBundle())/2 {
		t.Fatalf("saved %d seeds, the last of %d bytes; want one with whole history", saves, len(seed))
	}
}

// Whatever depth a job asks for, a seed without history gives it exactly what
// GitHub would have.
func TestASeedWithoutHistoryMatchesGitHubAtEveryDepth(t *testing.T) {
	gitPath := requireGit(t)
	fake := newFakeGitHub(t, gitPath)
	repo := fake.newRepository(t, "acme/app")
	tip := rewrittenHistory(repo)
	seeds := &memorySeeds{repository: "acme/app", writable: true}
	first := startGuest(t, fake, seeds)
	if _, err := first.checkout(t, "acme/app", tip, goodToken); err != nil {
		t.Fatal(err)
	}
	first.finish(t)
	seed, _, _ := seeds.snapshot()
	repo.commit(map[string]int{"src/next.txt": 1 << 10})

	for name, args := range map[string][]string{
		"depth 1":       {"--depth=1", "--no-tags"},
		"depth 2":       {"--depth=2", "--no-tags"},
		"depth 5":       {"--depth=5", "--no-tags"},
		"whole history": {"--no-tags"},
		"unshallow":     {"--depth=2147483647", "--no-tags"},
		"since":         {"--shallow-since=2001-01-01", "--no-tags"},
	} {
		t.Run(name, func(t *testing.T) {
			var got [2]string
			for i, store := range []SeedStore{noSeed(), seeded(seed)} {
				g := startGuest(t, fake, store)
				path := g.emptyClone(t, "acme/app")
				runGit(t, g.env, path, append(append([]string{"fetch", "--quiet"}, args...),
					"origin", "+refs/heads/main:refs/remotes/origin/main")...)
				runGit(t, g.env, path, "fsck", "--full", "--no-dangling")
				shallow, _ := os.ReadFile(filepath.Join(path, ".git", "shallow"))
				got[i] = runGit(t, g.env, path, "rev-list", "--objects", "refs/remotes/origin/main") + "\nshallow " + string(shallow)
			}
			if got[0] != got[1] {
				t.Fatalf("with the seed:\n%s\nfrom GitHub:\n%s", got[1], got[0])
			}
		})
	}
}

// Given a branch name, git lists refs before it fetches. That request says
// nothing about depth, so it must not decide which seed the job saves, even
// when the seed store has already answered.
func TestAFetchByBranchNameSavesASeedWithoutHistory(t *testing.T) {
	gitPath := requireGit(t)
	fake := newFakeGitHub(t, gitPath)
	repo := fake.newRepository(t, "acme/app")
	rewrittenHistory(repo)
	seeds := &memorySeeds{repository: "acme/app", writable: true}

	g := startGuest(t, fake, seeds)
	if g.service.prepare(context.Background(), "acme/app") {
		t.Fatal("a store without a seed prepared the mirror")
	}
	runGit(t, g.env, g.emptyClone(t, "acme/app"), "fetch", "--quiet", "--depth=1", "origin", "main")
	g.finish(t)

	seed, _, saves := seeds.snapshot()
	if refs := seedRefs(t, repo, seed); saves != 1 || !strings.Contains(refs, tipsPrefix+"main") {
		t.Fatalf("saved %d seeds, the last naming %q; want one with branch tips", saves, refs)
	}
}

// The refresh cuts the mirror's history while the job may still fetch. Later
// fetches of the same job get what GitHub would give.
func TestFetchesAfterARefreshWithoutHistoryAreComplete(t *testing.T) {
	gitPath := requireGit(t)
	fake := newFakeGitHub(t, gitPath)
	repo := fake.newRepository(t, "acme/app")
	tip := rewrittenHistory(repo)
	seeds := &memorySeeds{repository: "acme/app", writable: true, seed: repo.seedBundle(), created: time.Now().Add(-48 * time.Hour)}

	g := startGuest(t, fake, seeds)
	path, err := g.checkout(t, "acme/app", tip, goodToken)
	if err != nil {
		t.Fatal(err)
	}
	g.service.background.Wait()
	if !g.service.holdsTipsOnly() {
		t.Fatal("the refresh kept the old seed's history")
	}
	for _, step := range []struct{ arg, commits string }{{"--depth=4", "4"}, {"--unshallow", "8"}} {
		runGit(t, g.env, path, "fetch", "--quiet", "--no-tags", step.arg, "origin", "+refs/heads/main:refs/remotes/origin/main")
		if got := runGit(t, g.env, path, "rev-list", "--count", "refs/remotes/origin/main"); got != step.commits {
			t.Fatalf("%s gave %s commits, want %s", step.arg, got, step.commits)
		}
		runGit(t, g.env, path, "fsck", "--full", "--no-dangling")
	}
}
