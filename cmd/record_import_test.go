/**
 * [INPUT]: 依赖 cmd/record、新建测试文件、httptest 模拟 Data Service
 * [OUTPUT]: 覆盖 record import 的文件、内联数组、参数互斥、批量回执及退出码
 * [POS]: cmd/record 的导入命令测试，使用真实 Cobra 命令与 HTTP 客户端
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRecordImportRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name    string
		flags   []string
		content string
		issue   string
	}{
		{name: "missing app", flags: []string{"--entity", "order"}, content: "[{}]", issue: "--app"},
		{name: "blank app", flags: []string{"--app", " ", "--entity", "order"}, content: "[{}]", issue: "--app"},
		{name: "missing entity", flags: []string{"--app", "crm"}, content: "[{}]", issue: "--entity"},
		{name: "empty entity", flags: []string{"--app", "crm", "--entity", ""}, content: "[{}]", issue: "--entity"},
		{name: "extra argument", flags: []string{"--app", "crm", "--entity", "order", "extra"}, content: "[{}]", issue: "extra"},
		{name: "missing input flags", issue: "data-json"},
		{name: "missing file", flags: []string{"--json", "missing-orders.json"}, issue: "读取 JSON 文件失败"},
		{name: "empty file", content: " ", issue: "JSON 文件格式错误"},
		{name: "root object", content: `{"name":"A"}`, issue: "JSON 文件格式错误"},
		{name: "root null", content: "null", issue: "1–100"},
		{name: "empty array", content: "[]", issue: "1–100"},
		{name: "over limit", content: importRecordArray(101), issue: "1–100"},
		{name: "null record", content: "[{},null]", issue: "第 2 条"},
		{name: "scalar record", content: "[{},1]", issue: "第 2 条"},
		{name: "array record", content: "[{},[]]", issue: "第 2 条"},
		{name: "trailing json", content: "[{}] {}", issue: "JSON 文件格式错误"},
		{name: "trailing garbage", content: "[{}] x", issue: "JSON 文件格式错误"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			useRecordImportServer(t, func(_ http.ResponseWriter, _ *http.Request) {
				t.Error("invalid input reached the server")
			})
			flags := tc.flags
			if flags == nil || tc.name == "missing file" {
				flags = append([]string{"--app", "crm", "--entity", "order"}, flags...)
			}
			if tc.content != "" {
				flags = append(flags, "--json", writeRecordImportFile(t, tc.content))
			}

			output, err := executeRecordImport(flags...)

			if ExitCode(err) != 1 || !strings.Contains(err.Error(), tc.issue) || output != "" {
				t.Fatalf("output=%q error=%v, want exit 1 mentioning %q", output, err, tc.issue)
			}
		})
	}
}

func TestRecordImportRejectsInvalidInlineInput(t *testing.T) {
	useRecordImportServer(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("invalid input reached the server")
	})
	for _, tc := range []struct {
		name  string
		flags []string
		issue string
	}{
		{"both input flags", []string{"--json", "orders.json", "--data-json", "[{}]"}, "none of the others can be"},
		{"empty argument", []string{"--data-json", ""}, "--data-json 输入格式错误"},
		{"root object", []string{"--data-json", `{"name":"A"}`}, "--data-json 输入格式错误"},
		{"root null", []string{"--data-json", "null"}, "1–100"},
		{"empty array", []string{"--data-json", "[]"}, "1–100"},
		{"over limit", []string{"--data-json", importRecordArray(101)}, "1–100"},
		{"non-object record", []string{"--data-json", "[{},null]"}, "第 2 条"},
		{"trailing JSON", []string{"--data-json", "[{}] {}"}, "--data-json 输入格式错误"},
		{"file syntax", []string{"--data-json", "@orders.json"}, "--data-json 输入格式错误"},
		{"stdin syntax", []string{"--data-json", "-"}, "--data-json 输入格式错误"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := append([]string{"--app", "crm", "--entity", "order"}, tc.flags...)
			output, err := executeRecordImport(flags...)
			if ExitCode(err) != 1 || !strings.Contains(err.Error(), tc.issue) || output != "" {
				t.Fatalf("output=%q error=%v, want exit 1 mentioning %q", output, err, tc.issue)
			}
		})
	}
}

func TestRecordImportReportsBatchOutcome(t *testing.T) {
	tests := []struct {
		name     string
		records  string
		response string
		output   string
		exitCode int
	}{
		{
			name: "one record", records: `[{"amount":9007199254740993.123456789,"nested":{"id":9007199254740993}}]`,
			response: `{"code":200,"data":{"total":1,"successCount":1,"failedCount":0,"items":[{"index":0,"code":200,"recordID":"9007199254740993"}]}}`,
			output:   "Records: 1 total, 1 created, 0 failed\n",
		},
		{
			name: "one hundred records", records: importRecordArray(100),
			response: recordImportSuccessResponse(t, 100),
			output:   "Records: 100 total, 100 created, 0 failed\n",
		},
		{
			name: "partial success", records: "[{},{}]",
			response: `{"code":200,"data":{"total":2,"successCount":1,"failedCount":1,"items":[{"index":0,"code":200,"recordID":"9007199254740993"},{"index":1,"code":409,"msg":"编号已存在"}]}}`,
			output:   "Records: 2 total, 1 created, 1 failed\n  FAIL  Record 2 [409]: 编号已存在\n",
			exitCode: 1,
		},
		{
			name: "all failed", records: "[{}]",
			response: `{"code":200,"data":{"total":1,"successCount":0,"failedCount":1,"items":[{"index":0,"code":403,"msg":"字段不可写"}]}}`,
			output:   "Records: 1 total, 0 created, 1 failed\n  FAIL  Record 1 [403]: 字段不可写\n",
			exitCode: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			useRecordImportServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var request struct {
					AppKey    string          `json:"appKey"`
					EntityKey string          `json:"entityKey"`
					Records   json.RawMessage `json:"data"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if request.AppKey != "crm" || request.EntityKey != "order" || string(request.Records) != tc.records {
					t.Errorf("unexpected request: %+v", request)
				}
				_, _ = io.WriteString(w, tc.response)
			})
			sources := [][]string{
				{"--json", writeRecordImportFile(t, tc.records)},
				{"--data-json", " \n" + tc.records + "\n "},
			}
			for index, source := range sources {
				flags := append([]string{"--app", "crm", "--entity", "order"}, source...)
				output, err := executeRecordImport(flags...)
				if output != tc.output || ExitCode(err) != tc.exitCode || calls.Load() != int32(index+1) {
					t.Fatalf("%s: output=%q error=%v calls=%d, want %q exit %d and %d calls",
						source[0], output, err, calls.Load(), tc.output, tc.exitCode, index+1)
				}
			}
		})
	}
}

func TestRecordImportReportsRequestError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		issue    string
	}{
		{"permission denied", `{"code":403,"msg":"无批量创建权限"}`, "无批量创建权限"},
		{"incomplete receipt", `{"code":200,"data":{"total":1,"successCount":1,"failedCount":0,"items":[]}}`, "outcome unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			useRecordImportServer(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, tc.response)
			})
			path := writeRecordImportFile(t, "[{}]")

			output, err := executeRecordImport("--app", "crm", "--entity", "order", "--json", path)

			if ExitCode(err) != 1 || !strings.Contains(err.Error(), tc.issue) || output != "" || calls.Load() != 1 {
				t.Fatalf("output=%q error=%v calls=%d, want exit 1 mentioning %q", output, err, calls.Load(), tc.issue)
			}
		})
	}
}

func TestRecordImportRequiresCredentialsBeforeRequest(t *testing.T) {
	useRecordImportServer(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("an import without credentials reached the server")
	})
	setAccessTokenFlag(t, "")
	t.Setenv(EnvAccessToken, "")
	t.Setenv("MAKE_CLI_CONFIG_DIR", t.TempDir())

	output, err := executeRecordImport("--app", "crm", "--entity", "order", "--json", writeRecordImportFile(t, "[{}]"))

	if ExitCode(err) != 1 || !strings.Contains(err.Error(), "makecli login") || output != "" {
		t.Fatalf("output=%q error=%v, want exit 1 with login guidance", output, err)
	}
}

func TestRecordImportReportsOutputError(t *testing.T) {
	useRecordImportServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"code":200,"data":{"total":1,"successCount":1,"failedCount":0,"items":[{"index":0,"code":200,"recordID":"123"}]}}`)
	})
	reader, writer := io.Pipe()
	_ = reader.Close()
	t.Cleanup(func() { _ = writer.Close() })
	cmd := newRecordCmd()
	cmd.SetOut(writer)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"import", "--app", "crm", "--entity", "order", "--json", writeRecordImportFile(t, "[{}]")})

	if err := cmd.Execute(); ExitCode(err) != 1 || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("error=%v, want exit 1 with a closed output error", err)
	}
}

func useRecordImportServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	setProfile(t, "default")
	setAccessTokenFlag(t, "test-token")
	setContextFlag(t, "dev")
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	stubMetaServer(t, server.URL)
}

func executeRecordImport(flags ...string) (string, error) {
	var output bytes.Buffer
	cmd := newRecordCmd()
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"import"}, flags...))
	err := cmd.Execute()
	return output.String(), err
}

func writeRecordImportFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "orders.json")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func importRecordArray(count int) string {
	return "[" + strings.Repeat("{},", count-1) + "{}]"
}

func recordImportSuccessResponse(t *testing.T, count int) string {
	t.Helper()
	items := make([]map[string]any, count)
	for index := range items {
		items[index] = map[string]any{"index": index, "code": 200, "recordID": "9007199254740993"}
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"code":200,"data":{"total":%d,"successCount":%d,"failedCount":0,"items":%s}}`, count, count, encoded)
}
