package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/spf13/cobra"
)

func TestDeliveryHelpSeparatesPushBuildAndDeployment(t *testing.T) {
	for _, test := range []struct {
		name    string
		command *cobra.Command
		want    []string
	}{
		{"deploy", newDeployCmd(), []string{"BuildTask", "Beta Ready", "makecli app info"}},
		{"logs", newLogsDeployCmd(), []string{"exit 0", "Beta Ready", "makecli app info"}},
		{"apply", newApplyCmd(), []string{"separate deployment operation"}},
		{"save variable", newAppVariableAddCmd(), []string{"separate deployment operation"}},
		{"save secret", newAppSecretPutCmd(), []string{"separate deployment operation"}},
		{"delete config", newAppVariableDeleteCmd(), []string{"separate deployment operation"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			test.command.SetOut(&output)
			test.command.SetErr(&output)
			test.command.SetArgs([]string{"--help"})
			if err := test.command.Execute(); err != nil {
				t.Fatal(err)
			}
			for _, want := range test.want {
				if !strings.Contains(output.String(), want) {
					t.Errorf("help missing %q:\n%s", want, output.String())
				}
			}
		})
	}
}

func TestDeployWaitKeepsPushedSHAWhenLocalHeadChanges(t *testing.T) {
	setupDeployEnv(t)
	originalSHA := headSha(t)
	gitPushFunc = func(repo *git.Repository, _ *plumbing.Reference, _, _ string, _ bool) error {
		writeTestFile(t, appDSLPath, []byte("key: changed_app\nname: Changed App\ntype: Make.App\n"))
		_, err := stageAndCommit(repo, "edit after push")
		return err
	}
	queried := make(chan struct {
		appKey string
		sha    string
	}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/build/v1/build"):
			var request struct {
				CommitSha string `json:"commitSha"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, "invalid fixture request", http.StatusBadRequest)
				return
			}
			queried <- struct{ appKey, sha string }{r.Header.Get("X-Make-App-Key"), request.CommitSha}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": taskSnap(originalSHA, "SUCCESS", "DEPLOY")})
		case strings.HasSuffix(r.URL.Path, "/meta/v1/app"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{
				"key": "myapp", "meta": map[string]any{"appRole": "prod", "pairAppKey": "myapp_beta_"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	stubMetaServer(t, server.URL)

	command := newDeployCmd()
	command.SetArgs([]string{"--wait"})
	out := captureStdout(t, func() {
		if err := command.Execute(); err != nil {
			t.Fatalf("deploy --wait: %v", err)
		}
	})
	if headSha(t) == originalSHA {
		t.Fatal("probe did not change the local HEAD")
	}
	select {
	case request := <-queried:
		if request.appKey != "myapp" || request.sha != originalSHA {
			t.Errorf("wait follows app %q and commit %s, want myapp and %s", request.appKey, request.sha, originalSHA)
		}
	default:
		t.Fatal("wait did not query build progress")
	}
	if !strings.Contains(out, originalSHA) || strings.Contains(out, "Deployed '") {
		t.Errorf("push receipt must show its full commit without reporting deployment success:\n%s", out)
	}
}

func TestDeployCapturesCommitBeforeRepositoryPreparation(t *testing.T) {
	setupDeployEnv(t)
	repo, err := openRepo()
	if err != nil {
		t.Fatal(err)
	}
	original, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, "later", []byte("a different commit"))
	if _, err := stageAndCommit(repo, "later commit"); err != nil {
		t.Fatal(err)
	}
	later, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	tree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.Reset(&git.ResetOptions{Mode: git.HardReset, Commit: original.Hash()}); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := repo.Storer.SetReference(later); err != nil {
			t.Errorf("move HEAD during App lookup: %v", err)
			http.Error(w, "fixture error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{
			"key": "myapp", "meta": map[string]any{"appRole": "prod", "pairAppKey": "myapp_beta_"},
		}})
	}))
	t.Cleanup(server.Close)
	stubMetaServer(t, server.URL)
	pushed, err := runDeploy(false)
	if err != nil {
		t.Fatal(err)
	}
	if pushed.commit != original.Hash() || headSha(t) != later.Hash().String() {
		t.Fatalf("got pushed commit %s and local HEAD %s, want %s and %s", pushed.commit, headSha(t), original.Hash(), later.Hash())
	}
}

func TestPushHeadUsesCapturedCommitAndPreservesNonFastForwardProtection(t *testing.T) {
	setupDeployEnv(t)
	repo, err := openRepo()
	if err != nil {
		t.Fatal(err)
	}
	original, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, "new-file", []byte("later commit"))
	if _, err := stageAndCommit(repo, "later commit"); err != nil {
		t.Fatal(err)
	}
	newHead, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	remote := newBareRemote(t)
	if err := pushHead(repo, original, remote, "", false); err != nil {
		t.Fatal(err)
	}
	assertRemoteHash := func(want string) {
		t.Helper()
		destination, err := git.PlainOpen(remote)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := destination.Reference(plumbing.NewBranchReferenceName(deployBranch), false)
		if err != nil || ref.Hash().String() != want {
			t.Fatalf("remote main = %v, error %v, want %s", ref, err, want)
		}
	}
	assertRemoteHash(original.Hash().String())
	if err := pushHead(repo, newHead, remote, "", false); err != nil {
		t.Fatal(err)
	}
	if err := pushHead(repo, original, remote, "", false); err == nil {
		t.Fatal("pushing an older commit must require force")
	}
	assertRemoteHash(newHead.Hash().String())
	if err := pushHead(repo, original, remote, "", true); err != nil {
		t.Fatal(err)
	}
	assertRemoteHash(original.Hash().String())
}

func TestBuildStatusShowsURLOnlyForMatchingReadyDeployment(t *testing.T) {
	setupDeployEnv(t)
	sha := headSha(t)
	for _, test := range []struct {
		name     string
		status   string
		commit   string
		tenantID string
		appKey   string
		wantURL  bool
	}{
		{"same commit ready", "Ready", sha, "87", "myapp", true},
		{"build succeeded and beta pending", "Pending", sha, "87", "myapp", false},
		{"old deployment is ready", "Ready", strings.Repeat("a", 40), "87", "myapp", false},
		{"another application", "Ready", sha, "87", "another_app", false},
		{"another tenant", "Ready", sha, "88", "myapp", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/build/v1/build"):
					task := taskSnap(sha, "SUCCESS", "DEPLOY")
					task["orgId"] = 87
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": task})
				case strings.HasSuffix(r.URL.Path, "/deployment/v1/deployment/overview"):
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{
						"appKey": test.appKey, "tenantID": test.tenantID, "preview": map[string]any{
							"status": test.status, "commitSha": test.commit, "url": previewURLFixture,
						},
					}})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			stubMetaServer(t, server.URL)

			out := captureStdout(t, func() {
				if err := runDeployStatus(false, 0, outputJSON); err != nil {
					t.Fatal(err)
				}
			})
			var result buildStatusView
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			if result.BuildTask == nil || result.Status != "SUCCESS" || (result.URL != "") != test.wantURL {
				t.Errorf("unexpected BuildTask view: %s", out)
			}
		})
	}
}
