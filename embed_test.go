/**
 * [INPUT]: 依赖 bytes、testing、internal/skillcontent 的 Names/Read
 * [OUTPUT]: 真实嵌入 FS 的冒烟测试及发布指引验收
 * [POS]: 根包 embed.go 的配套测试，钉住 embed 通路真的接上了 skills/ submodule（makeui 存在、带 frontmatter、references 非空）
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package main

import (
	"bytes"
	"testing"

	"github.com/qfeius/makecli/internal/skillcontent"
)

func TestPlatformSkillsFS(t *testing.T) {
	fsys := platformSkillsFS()
	if len(skillcontent.Names(fsys)) == 0 {
		t.Fatal("embedded FS has no skills; run `make sync`")
	}
	res, err := skillcontent.Read(fsys, "makeui")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(res.Content, []byte("---\n")) && !bytes.HasPrefix(res.Content, []byte("---\r\n")) {
		t.Fatalf("makeui SKILL.md lacks frontmatter: %q", res.Content[:min(len(res.Content), 40)])
	}
	refs, err := skillcontent.Read(fsys, "makeui/references")
	if err != nil || len(refs.Entries) == 0 {
		t.Fatalf("makeui/references: entries=%v err=%v", refs.Entries, err)
	}
}

func TestEmbeddedMakeDeliveryGuidance(t *testing.T) {
	fsys := platformSkillsFS()
	checks := []struct {
		path     string
		required []string
		obsolete []string
	}{
		{
			path:     "makecli",
			required: []string{"#verify-the-beta-deployment", "BuildTask", "deployment.preview.commitSha"},
			obsolete: []string{"one call, one verdict", "to determine the deployment result."},
		},
		{
			path: "makecli/references/cli-reference.md",
			required: []string{
				"#### Verify the Beta deployment",
				"`phase=DEPLOY` is diagnostic information",
				"deployment.tenantID === tenantID",
				"currentBetaKey === betaAppKey",
				"deployment.preview.commitSha === commitSha",
			},
			obsolete: []string{"For status, use `app deploy --status` for Beta"},
		},
		{
			path: "make-app-runtime",
			required: []string{
				"Beta `Ready` for the same App and full commit SHA",
				"`makecli` Skill's **Verify the Beta deployment** procedure",
			},
		},
	}
	for _, check := range checks {
		result, err := skillcontent.Read(fsys, check.path)
		if err != nil {
			t.Fatal(err)
		}
		for _, snippet := range check.required {
			if !bytes.Contains(result.Content, []byte(snippet)) {
				t.Errorf("%s is missing %q; pin the reviewed make-platform-skills revision", check.path, snippet)
			}
		}
		for _, snippet := range check.obsolete {
			if bytes.Contains(result.Content, []byte(snippet)) {
				t.Errorf("%s still contains superseded delivery guidance %q", check.path, snippet)
			}
		}
	}
}
