/**
 * [INPUT]: 依赖 Client.BulkCreateRecords、json.RawMessage、httptest
 * [OUTPUT]: 验证批量创建请求契约、逐项回执、明确拒绝和结果待确认
 * [POS]: internal/api 批量创建记录的 HTTP 契约测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const bulkCreateSuccess = `{"code":200,"data":{"total":1,"successCount":1,"failedCount":0,"items":[{"index":0,"code":200,"recordID":"9007199254740993"}]}}`

func TestBulkCreateRecordsRequest(t *testing.T) {
	const record = `{"amount":9007199254740993.123456789,"children":[9007199254740995]}`
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assertBulkCreateRequest(t, r, record)
		_, _ = io.WriteString(w, bulkCreateSuccess)
	}))
	defer server.Close()

	batch, err := New(server.URL, "test-token").BulkCreateRecords("crm", "order", []json.RawMessage{json.RawMessage(record)})
	if err != nil {
		t.Fatal(err)
	}
	want := BulkCreateRecordItem{Index: 0, Code: 200, RecordID: "9007199254740993"}
	if calls.Load() != 1 || batch.Total != 1 || batch.SuccessCount != 1 || batch.FailedCount != 0 ||
		len(batch.Items) != 1 || batch.Items[0] != want {
		t.Fatalf("calls=%d, batch=%+v; want one call and one successful item", calls.Load(), batch)
	}
}

func assertBulkCreateRequest(t *testing.T, r *http.Request, record string) {
	t.Helper()
	if r.Method != http.MethodPost || r.URL.RequestURI() != "/data/v1/record" {
		t.Errorf("request = %s %s", r.Method, r.URL.RequestURI())
	}
	for name, want := range map[string]string{
		"Content-Type":   "application/json",
		"Authorization":  "Bearer test-token",
		"X-Make-Target":  "MakeService.BulkCreateResource",
		"X-Make-App-Key": "crm",
		"X-Make-Source":  "cli",
		"X-Dry-Run":      "",
	} {
		if got := r.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	logID := r.Header.Get("X-Log-Id")
	if logID == "" || !strings.HasPrefix(r.Header.Get("Traceparent"), "00-"+logID+"-") {
		t.Error("expected existing trace headers to be forwarded")
	}
	var body struct {
		AppKey    string            `json:"appKey"`
		EntityKey string            `json:"entityKey"`
		Records   []json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("decode request: %v", err)
	} else if body.AppKey != "crm" || body.EntityKey != "order" ||
		len(body.Records) != 1 || string(body.Records[0]) != record {
		t.Errorf("request must retain app/entity and original record: %+v", body)
	}
}

func TestBulkCreateRecordsReturnsFailedRows(t *testing.T) {
	for _, test := range []struct {
		name     string
		body     string
		success  int
		failedAt int
	}{
		{
			name: "partial",
			body: `{"code":200,"data":{"total":2,"successCount":1,"failedCount":1,"items":[` +
				`{"index":0,"code":200,"recordID":"123"},{"index":1,"code":409,"msg":"duplicate","data":{"fields":["name"]}}]}}`,
			success: 1, failedAt: 1,
		},
		{
			name: "all failed",
			body: `{"code":200,"data":{"total":2,"successCount":0,"failedCount":2,"items":[` +
				`{"index":0,"code":409,"msg":"duplicate"},{"index":1,"code":500,"msg":"error"}]}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := bulkCreateResponseServer(http.StatusOK, test.body)
			defer server.Close()

			batch, err := New(server.URL, "test-token").BulkCreateRecords("crm", "order", bulkCreateTestRecords(2))
			if err != nil {
				t.Fatal(err)
			}
			if batch.Total != 2 || batch.SuccessCount != test.success || batch.FailedCount != 2-test.success ||
				len(batch.Items) != 2 {
				t.Fatalf("unexpected batch: %+v", batch)
			}
			want := BulkCreateRecordItem{Index: test.failedAt, Code: 409, Message: "duplicate"}
			if batch.Items[test.failedAt] != want {
				t.Errorf("failed item = %+v, want %+v", batch.Items[test.failedAt], want)
			}
		})
	}
}

func TestBulkCreateRecordsRequestRejections(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		marker string
		auth   bool
	}{
		{"permission", http.StatusForbidden, `{"code":403,"msg":"bulk create forbidden"}`, "bulk create forbidden", false},
		{"missing entity", http.StatusOK, `{"code":404,"msg":"entity not found"}`, "entity not found", false},
		{"invalid credentials", http.StatusOK, `{"code":990300403,"msg":"token invalid"}`, "token invalid", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := bulkCreateResponseServer(test.status, test.body)
			defer server.Close()

			_, err := New(server.URL, "test-token").BulkCreateRecords("crm", "order", bulkCreateTestRecords(1))
			if err == nil || errors.Is(err, ErrBulkCreateOutcomeUnknown) || !strings.Contains(err.Error(), test.marker) {
				t.Fatalf("expected original API rejection %q, got %v", test.marker, err)
			}
			if errors.Is(err, ErrAuthFailed) != test.auth {
				t.Errorf("authentication error classification mismatch: %v", err)
			}
		})
	}
}

func TestBulkCreateRecordsIncompleteOutcome(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
	}{
		{"malformed response", "not JSON"},
		{"missing envelope code", `{"msg":"not a Make response"}`},
		{"missing batch", `{"code":200}`},
		{"invalid batch type", `{"code":200,"data":true}`},
		{"upstream error envelope", `{"code":504,"msg":"gateway timeout"}`},
		{"missing rows", `{"code":200,"data":{"total":1,"successCount":1,"failedCount":0,"items":[]}}`},
		{"wrong total", strings.Replace(bulkCreateSuccess, `"total":1`, `"total":2`, 1)},
		{"wrong counts", strings.Replace(bulkCreateSuccess, `"successCount":1`, `"successCount":0`, 1)},
		{"missing zero count", strings.Replace(bulkCreateSuccess, `"failedCount":0,`, "", 1)},
		{"wrong index", strings.Replace(bulkCreateSuccess, `"index":0`, `"index":1`, 1)},
		{"missing zero index", strings.Replace(bulkCreateSuccess, `"index":0,`, "", 1)},
		{"missing row code", strings.Replace(bulkCreateSuccess, `"index":0,"code":200`, `"index":0`, 1)},
		{"missing ID", strings.Replace(bulkCreateSuccess, `,"recordID":"9007199254740993"`, "", 1)},
		{"numeric ID", strings.Replace(bulkCreateSuccess, `"9007199254740993"`, `9007199254740993`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := bulkCreateResponseServer(http.StatusOK, test.body)
			defer server.Close()

			_, err := New(server.URL, "test-token").BulkCreateRecords("crm", "order", bulkCreateTestRecords(1))
			if !errors.Is(err, ErrBulkCreateOutcomeUnknown) {
				t.Fatalf("expected unknown outcome, got %v", err)
			}
		})
	}
}

func TestBulkCreateRecordsGatewayError(t *testing.T) {
	server := bulkCreateResponseServer(http.StatusBadGateway, bulkCreateSuccess)
	defer server.Close()

	_, err := New(server.URL, "test-token").BulkCreateRecords("crm", "order", bulkCreateTestRecords(1))
	if !errors.Is(err, ErrBulkCreateOutcomeUnknown) {
		t.Fatalf("expected HTTP gateway error to take precedence over JSON envelope, got %v", err)
	}
}

func TestBulkCreateRecordsRequestTimeoutOutcomeUnknown(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP timeout", http.StatusRequestTimeout, bulkCreateSuccess},
		{"business timeout", http.StatusOK, `{"code":408,"msg":"request timeout"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := bulkCreateResponseServer(test.status, test.body)
			defer server.Close()

			_, err := New(server.URL, "test-token").BulkCreateRecords("crm", "order", bulkCreateTestRecords(1))
			if !errors.Is(err, ErrBulkCreateOutcomeUnknown) {
				t.Fatalf("expected timeout outcome to be unknown, got %v", err)
			}
		})
	}
}

func TestBulkCreateRecordsDoesNotFollowRedirects(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/data/v1/record" {
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
		_, _ = io.WriteString(w, bulkCreateSuccess)
	}))
	defer server.Close()

	client := New(server.URL, "test-token")
	_, err := client.BulkCreateRecords("crm", "order", bulkCreateTestRecords(1))
	if !errors.Is(err, ErrBulkCreateOutcomeUnknown) || calls.Load() != 1 {
		t.Fatalf("expected one request with unknown outcome, got %d requests and %v", calls.Load(), err)
	}
	if client.httpClient.CheckRedirect != nil {
		t.Fatal("bulk creation changed the shared HTTP client's redirect policy")
	}
}

func TestBulkCreateRecordsDoesNotRetryAfterTimeout(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer server.Close()

	client := New(server.URL, "test-token")
	client.httpClient.Timeout = 150 * time.Millisecond
	_, err := client.BulkCreateRecords("crm", "order", bulkCreateTestRecords(1))
	if !errors.Is(err, ErrBulkCreateOutcomeUnknown) || calls.Load() != 1 {
		t.Fatalf("expected one request with unknown outcome, got %d requests and %v", calls.Load(), err)
	}
}

func TestBulkCreateRecordsDoesNotRetryAfterTruncatedResponse(t *testing.T) {
	const record = `{"name":"test"}`
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assertBulkCreateRequest(t, r, record)
		w.Header().Set("Content-Length", strconv.Itoa(len(bulkCreateSuccess)+1))
		_, _ = io.WriteString(w, bulkCreateSuccess)
	}))
	defer server.Close()

	_, err := New(server.URL, "test-token").BulkCreateRecords("crm", "order", bulkCreateTestRecords(1))
	if !errors.Is(err, ErrBulkCreateOutcomeUnknown) || !errors.Is(err, io.ErrUnexpectedEOF) || calls.Load() != 1 {
		t.Fatalf("expected one request and an unknown outcome after truncated response, got %d requests and %v", calls.Load(), err)
	}
}

func TestBulkCreateRecordsDebugHidesBodies(t *testing.T) {
	const record = `{"name":"private-input"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBulkCreateRequest(t, r, record)
		_, _ = io.WriteString(w, bulkCreateSuccess)
	}))
	defer server.Close()

	var logs bytes.Buffer
	client := New(server.URL, "test-token", WithDebug(true, DebugText))
	client.debug.w = &logs
	if _, err := client.BulkCreateRecords("crm", "order", []json.RawMessage{json.RawMessage(record)}); err != nil {
		t.Fatal(err)
	}
	if output := logs.String(); strings.Contains(output, "private-input") || strings.Contains(output, "9007199254740993") ||
		strings.Contains(output, "test-token") ||
		!strings.Contains(output, "MakeService.BulkCreateResource") || !strings.Contains(output, "200 OK") {
		t.Fatal("expected logs retaining request target and response status without bodies or token")
	}
	if client.debug.hideBody {
		t.Fatal("bulk creation changed the shared debug sink's policy")
	}
}

func bulkCreateTestRecords(count int) []json.RawMessage {
	records := make([]json.RawMessage, count)
	for i := range records {
		records[i] = json.RawMessage(`{"name":"test"}`)
	}
	return records
}

func bulkCreateResponseServer(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}
