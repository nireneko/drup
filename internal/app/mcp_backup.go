package app

import (
	"encoding/json"
	"fmt"
	"github.com/nireneko/drup/internal/backup"
	"github.com/nireneko/drup/internal/report"
	"os"
	"path/filepath"
)

func backupParams(args json.RawMessage) (string, error) {
	var p struct {
		ProjectPath string `json:"project_path"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if p.ProjectPath == "" {
		return "", fmt.Errorf("project_path is required")
	}
	return p.ProjectPath, nil
}
func realHandleRestoreRecover(args json.RawMessage) (json.RawMessage, error) {
	var p struct {
		ProjectPath string `json:"project_path"`
		JournalID   string `json:"journal_id"`
		Confirm     bool   `json:"confirm"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, err
	}
	if p.ProjectPath == "" || p.JournalID == "" {
		return nil, fmt.Errorf("project_path and journal_id are required")
	}
	if err := backup.NewManager(p.ProjectPath).Recover(p.ProjectPath, p.JournalID, p.Confirm); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]interface{}{"journal_id": p.JournalID, "filesystem_recovered": true})
}

func realHandleRestoreCheck(args json.RawMessage) (json.RawMessage, error) {
	var p struct {
		ProjectPath string `json:"project_path"`
		BackupID    string `json:"backup_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, err
	}
	if p.ProjectPath == "" || p.BackupID == "" {
		return nil, fmt.Errorf("project_path and backup_id are required")
	}
	plan, err := backup.NewManager(p.ProjectPath).RestoreCheck(p.ProjectPath, p.BackupID)
	if err != nil {
		return nil, err
	}
	return json.Marshal(plan)
}

func realHandleTestBackupCreate(args json.RawMessage) (json.RawMessage, error) {
	p, err := backupParams(args)
	if err != nil {
		return nil, err
	}
	m, err := backup.NewManager(p).Create(p)
	if err != nil {
		return nil, err
	}
	return json.Marshal(m)
}
func realHandleTestBackupList(args json.RawMessage) (json.RawMessage, error) {
	p, err := backupParams(args)
	if err != nil {
		return nil, err
	}
	v, err := backup.NewManager(p).List(p)
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}
func realHandleTestBackupRestore(args json.RawMessage) (json.RawMessage, error) {
	var p struct {
		ProjectPath string `json:"project_path"`
		BackupID    string `json:"backup_id"`
		Confirm     bool   `json:"confirm"`
		PlanID      string `json:"plan_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, err
	}
	if p.ProjectPath == "" || p.BackupID == "" {
		return nil, fmt.Errorf("project_path and backup_id are required")
	}
	if err := backup.NewManager(p.ProjectPath).RestoreWithPlan(p.ProjectPath, p.BackupID, p.PlanID, p.Confirm); err != nil {
		return nil, err
	}
	journals, err := backup.ListRestoreJournals(p.ProjectPath)
	if err != nil || len(journals) == 0 {
		return nil, fmt.Errorf("restore completed but its journal could not be read: %w", err)
	}
	return json.Marshal(map[string]interface{}{"backup_id": p.BackupID, "restored": true, "restore_journal": journals[0]})
}
func realHandleTestBackupDelete(args json.RawMessage) (json.RawMessage, error) {
	var p struct {
		ProjectPath string `json:"project_path"`
		BackupID    string `json:"backup_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, err
	}
	if p.ProjectPath == "" || p.BackupID == "" {
		return nil, fmt.Errorf("project_path and backup_id are required")
	}
	if err := backup.NewManager(p.ProjectPath).Delete(p.ProjectPath, p.BackupID); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]interface{}{"backup_id": p.BackupID, "deleted": true})
}

func realHandleGenerateReport(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath      string `json:"project_path"`
		ReportType       string `json:"report_type"`
		IncludeScanData  bool   `json:"include_scan_data"`
		IncludePatchList bool   `json:"include_patch_list"`
		RunID            string `json:"run_id"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}

	reportType := params.ReportType
	if reportType == "" {
		reportType = "both"
	}
	// An unrecognized type used to return success with no files written.
	switch reportType {
	case "json", "markdown", "both":
	default:
		return nil, fmt.Errorf("invalid report_type %q: use json, markdown or both", params.ReportType)
	}

	if params.RunID != "" {
		store, _, err := canonicalRunStore(params.ProjectPath)
		if err != nil {
			return nil, err
		}
		run, err := store.Get(params.RunID)
		if err != nil {
			return nil, err
		}
		data, err := report.BuildFromRun(run)
		if err != nil {
			return nil, fmt.Errorf("report snapshot: %w", err)
		}
		return writeReportFiles(params.ProjectPath, reportType, data)
	}

	// Legacy reports remain available for callers without a run snapshot.
	// Run-bound callers above never reach this scanner path.
	// Collect report data.
	data := &report.ReportData{
		ProjectPath:     params.ProjectPath,
		Resolved:        []report.ResolvedItem{},
		Pending:         []report.PendingItem{},
		PipelineMetrics: snapshotMetrics(),
	}

	// Get live scan data if requested
	modulesChecked := 0
	if params.IncludeScanData {
		result, filtered, err := DoValidate(params.ProjectPath, "")
		if err != nil {
			return nil, fmt.Errorf("scan for report: %w", err)
		}
		data.TotalErrors = len(filtered)
		if result != nil {
			modulesChecked = len(result.Modules)
		}

		// Convert scan errors to pending items
		for _, depErr := range filtered {
			data.Pending = append(data.Pending, report.PendingItem{
				Module:          extractModuleName(depErr.File),
				Type:            string(depErr.Severity),
				Error:           depErr.Message,
				SuggestedAction: fmt.Sprintf("Fix deprecation at %s:%d", depErr.File, depErr.Line),
			})
		}
	}

	// Count patches from composer.json for the report summary. Patch inventory
	// is operational data, not model-token usage.
	patchesApplied := 0
	if params.IncludePatchList {
		composerPath := filepath.Join(params.ProjectPath, "composer.json")
		if composerData, err := os.ReadFile(composerPath); err == nil {
			var composerJSON struct {
				Extra struct {
					Patches map[string]patchList `json:"patches"`
				} `json:"extra"`
			}
			if json.Unmarshal(composerData, &composerJSON) == nil {
				for _, entries := range composerJSON.Extra.Patches {
					for range entries {
						patchesApplied++
					}
				}
			}
		}
	}

	result := map[string]interface{}{
		"success":              true,
		"json_report_path":     "",
		"markdown_report_path": "",
		"summary": map[string]interface{}{
			"total_modules_checked": modulesChecked,
			"patches_applied":       patchesApplied,
			"errors_remaining":      data.TotalErrors,
		},
	}

	if reportType == "json" || reportType == "both" {
		jsonData, err := report.GenerateJSON(data)
		if err != nil {
			return nil, fmt.Errorf("generate JSON report: %w", err)
		}
		jsonPath := filepath.Join(params.ProjectPath, "drup-report.json")
		if err := os.WriteFile(jsonPath, jsonData, 0o644); err != nil {
			return nil, fmt.Errorf("write JSON report: %w", err)
		}
		result["json_report_path"] = jsonPath
	}

	if reportType == "markdown" || reportType == "both" {
		mdData, err := report.GenerateMarkdown(data)
		if err != nil {
			return nil, fmt.Errorf("generate markdown report: %w", err)
		}
		mdPath := filepath.Join(params.ProjectPath, "drup-report.md")
		if err := os.WriteFile(mdPath, []byte(mdData), 0o644); err != nil {
			return nil, fmt.Errorf("write markdown report: %w", err)
		}
		result["markdown_report_path"] = mdPath
	}

	return json.Marshal(result)
}

func writeReportFiles(projectPath, reportType string, data *report.ReportData) (json.RawMessage, error) {
	result := map[string]interface{}{"success": true, "json_report_path": "", "markdown_report_path": "", "summary": map[string]interface{}{"errors_remaining": data.TotalErrors, "patches_applied": len(data.AfterPatches())}}
	if reportType == "json" || reportType == "both" {
		raw, err := report.GenerateJSON(data)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(projectPath, "drup-report.json")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			return nil, err
		}
		result["json_report_path"] = path
	}
	if reportType == "markdown" || reportType == "both" {
		raw, err := report.GenerateMarkdown(data)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(projectPath, "drup-report.md")
		if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
			return nil, err
		}
		result["markdown_report_path"] = path
	}
	return json.Marshal(result)
}
