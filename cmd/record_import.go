/**
 * [INPUT]: 依赖 Cobra、encoding/json、cmd/client 和 internal/api 的批量创建契约
 * [OUTPUT]: 提供 newRecordImportCmd，读取文件或内联 JSON 数组并输出文本导入回执
 * [POS]: cmd/record 的 import 子命令，按输入对象序号报告服务端逐条失败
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
	"os"
	"strings"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

const maxRecordImportRecords = 100

func newRecordImportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Create records from a JSON array",
		Long:  "Create 1–100 records in one request. Use either --json for a file path or --data-json for an inline JSON array of record objects.",
		Example: `  makecli record import --app crm --entity order --json orders.json
  makecli record import --app crm --entity order --data-json '[{"order_no":"A-001"}]'`,
		Args:         validateRecordImportArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			appKey, _ := cmd.Flags().GetString("app")
			entityKey, _ := cmd.Flags().GetString("entity")
			records, err := loadRecordImportInput(cmd)
			if err != nil {
				return err
			}
			return runRecordImport(cmd.OutOrStdout(), appKey, entityKey, records)
		},
	}
	cmd.Flags().String("json", "", "path to a JSON file containing a record array")
	cmd.Flags().String("data-json", "", "inline JSON array of record objects")
	cmd.MarkFlagsOneRequired("json", "data-json")
	cmd.MarkFlagsMutuallyExclusive("json", "data-json")
	return cmd
}

func validateRecordImportArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.NoArgs(cmd, args); err != nil {
		return err
	}
	for _, name := range []string{"app", "entity"} {
		value, _ := cmd.Flags().GetString(name)
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("--%s is required", name)
		}
	}
	return nil
}

func runRecordImport(output io.Writer, appKey, entityKey string, records []json.RawMessage) error {
	client, err := newClientFromProfile()
	if err != nil {
		return err
	}

	batch, err := client.BulkCreateRecords(appKey, entityKey, records)
	if errors.Is(err, api.ErrBulkCreateOutcomeUnknown) {
		return fmt.Errorf("record import outcome unknown. Check existing records before retrying: %w", err)
	}
	if err != nil {
		return err
	}
	if _, err := io.WriteString(output, formatRecordImportSummary(batch)); err != nil {
		return fmt.Errorf("record import was processed but the summary could not be written: %w", err)
	}
	if batch.FailedCount > 0 {
		return &commandOutputError{fmt.Errorf("%d of %d records failed to import", batch.FailedCount, batch.Total)}
	}
	return nil
}

func loadRecordImportInput(cmd *cobra.Command) ([]json.RawMessage, error) {
	if cmd.Flags().Changed("data-json") {
		inlineJSON, _ := cmd.Flags().GetString("data-json")
		return parseRecordImportRecords([]byte(inlineJSON), "--data-json 输入")
	}
	path, _ := cmd.Flags().GetString("json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 JSON 文件失败: %w", err)
	}
	return parseRecordImportRecords(raw, "JSON 文件")
}

func parseRecordImportRecords(raw []byte, source string) ([]json.RawMessage, error) {
	var records []json.RawMessage
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("%s格式错误: %w", source, err)
	}
	if len(records) == 0 || len(records) > maxRecordImportRecords {
		return nil, fmt.Errorf("%s必须包含 1–%d 条记录", source, maxRecordImportRecords)
	}
	for index, record := range records {
		if !bytes.HasPrefix(bytes.TrimSpace(record), []byte{'{'}) {
			return nil, fmt.Errorf("%s的第 %d 条记录必须是对象", source, index+1)
		}
	}
	return records, nil
}

func formatRecordImportSummary(batch api.BulkCreateRecordsResult) string {
	var summary strings.Builder
	_, _ = fmt.Fprintf(&summary, "Records: %d total, %d created, %d failed\n", batch.Total, batch.SuccessCount, batch.FailedCount)
	for _, item := range batch.Items {
		if item.Code == http.StatusOK {
			continue
		}
		_, _ = fmt.Fprintf(&summary, "  FAIL  Record %d [%d]: %s\n", item.Index+1, item.Code, item.Message)
	}
	return summary.String()
}
