package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/sglavoie/dev-helpers/go/goback/pkg/config"
	"github.com/sglavoie/dev-helpers/go/goback/pkg/db"
	"github.com/sglavoie/dev-helpers/go/goback/pkg/printer"
	"github.com/sglavoie/dev-helpers/go/goback/pkg/rsyncstatus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var profilesCmd = &cobra.Command{
	Use: "profiles", Args: cobra.NoArgs,
	Short:       "List profiles and show which an unqualified run would select",
	Annotations: withProfileResolution(profileNotRequired),
	RunE:        func(cmd *cobra.Command, args []string) error { return printProfiles(cmd.OutOrStdout()) },
}

var statusCmd = &cobra.Command{
	Use: "status", Args: cobra.NoArgs,
	Short:       "Show configured backups, including those never recorded in history",
	Long:        "Show configured snapshot backups, daily companions, and the global mirror, including backups with no retained history. By default all profiles are shown; --profile narrows the report. Select one of --daily, --weekly, --monthly, --mirror, or --companions to filter backup types. --older-than marks last successes older than a duration such as 48h or 168h. --check exits nonzero for unhealthy or empty results; without --older-than it assesses outcomes only, not age. This command does not change configuration or history and does not require mounted drives.",
	Annotations: withProfileResolution(profileNotRequired),
	// Status is read by scripts and menu-bar tools: an error is one message on
	// stderr, not the message followed by the usage text.
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		older, _ := cmd.Flags().GetDuration("older-than")
		if older < 0 || (cmd.Flags().Changed("older-than") && older == 0) {
			return fmt.Errorf("--older-than must be a positive duration, such as 48h")
		}
		kind := ""
		for _, name := range statusSelectors {
			selected, _ := cmd.Flags().GetBool(name)
			if selected {
				kind = name
			}
		}
		names, err := overviewProfiles()
		if err != nil {
			return err
		}
		path, err := db.Path()
		if err != nil {
			return fmt.Errorf("locate backup history: %w", err)
		}
		_, statErr := os.Stat(path)
		if statErr != nil && !os.IsNotExist(statErr) {
			return fmt.Errorf("read backup history: %w", statErr)
		}
		history, err := db.ReadSummary()
		if err != nil {
			return fmt.Errorf("read backup history: %w", err)
		}
		now := time.Now()
		rows, err := configuredStatus(names, history, now, older)
		if err != nil {
			return err
		}
		report := statusReport{GeneratedAt: now.Format(time.RFC3339), DBPath: path, DBExists: statErr == nil, Backups: filterStatus(rows, kind)}
		rows = report.Backups
		asJSON, _ := cmd.Flags().GetBool("json")
		if asJSON {
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(report); err != nil {
				return err
			}
		} else {
			printStatus(cmd.OutOrStdout(), report)
		}
		check, _ := cmd.Flags().GetBool("check")
		if check {
			// stdout stays valid JSON even when a health check fails.
			return checkStatus(rows)
		}
		return nil
	},
}

var statusSelectors = []string{"daily", "weekly", "monthly", "mirror", "companions"}

func init() {
	statusCmd.Flags().Duration("older-than", 0, "Mark last successes older than this duration (e.g. 48h, 168h)")
	statusCmd.Flags().Bool("json", false, "Output configured backup status as JSON")
	statusCmd.Flags().Bool("check", false, "Exit nonzero for failed, interrupted, stale, never-successful, or empty results")
	for _, name := range statusSelectors {
		statusCmd.Flags().Bool(name, false, "Show only "+name+" backups")
	}
	statusCmd.MarkFlagsMutuallyExclusive(statusSelectors...)
	RootCmd.AddCommand(profilesCmd, statusCmd)
}

func overviewProfiles() ([]string, error) {
	if config.ProfileFlag != "" {
		return config.SelectProfiles()
	}
	return config.ProfileNames(), nil
}

func configuredKinds(name string) []string {
	var kinds []string
	for _, kind := range []string{"daily", "weekly", "monthly"} {
		if viper.IsSet("profiles." + name + ".rsync." + kind + ".archive") {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

func printProfiles(w io.Writer) error {
	names, err := overviewProfiles()
	if err != nil {
		return err
	}
	automatic, selectionErr := config.DefaultProfiles()
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	t := table.NewWriter()
	t.AppendHeader(table.Row{"Profile", "Auto-selected", "Hostname", "Host match", "Source", "Destination", "Backups"})
	for _, name := range names {
		prefix := "profiles." + name + "."
		host := viper.GetString(prefix + "hostname")
		match, selected := "-", "no"
		if host != "" {
			match = "no"
			if host == hostname {
				match = "yes"
			}
		}
		if slices.Contains(automatic, name) {
			selected = "yes"
		}
		t.AppendRow(table.Row{name, selected, host, match, viper.GetString(prefix + "source"), viper.GetString(prefix + "destination"), strings.Join(configuredKinds(name), ", ")})
	}
	if len(names) == 0 {
		fmt.Fprintln(w, "No backup profiles configured.")
		return nil
	}
	fmt.Fprintln(w, t.Render())
	if selectionErr != nil {
		fmt.Fprintf(w, "Automatic selection unavailable: %v\n", selectionErr)
	}
	return nil
}

// statusReport is the `status --json` document. Times are RFC 3339 with the
// local offset; history itself stores local wall-clock times without one.
type statusReport struct {
	GeneratedAt string      `json:"generated_at"`
	DBPath      string      `json:"db_path"`
	DBExists    bool        `json:"db_exists"`
	Backups     []statusRow `json:"backups"`
}

type statusRow struct {
	Profile       string  `json:"profile"`
	BackupType    string  `json:"backup_type"`
	LastSuccess   *string `json:"last_success"`
	LatestAttempt *string `json:"latest_attempt"`
	ExitCode      *int    `json:"exit_code"`
	Result        string  `json:"result"`
	Freshness     string  `json:"freshness"`
	// The recorded local timestamps, for the human-readable report's ages.
	lastSuccessRaw, latestAttemptRaw *string
}

const historyTimestamp = "2006-01-02 15:04:05"

// historyTime reads a history timestamp as local wall-clock time.
func historyTime(value string) (time.Time, error) {
	return time.ParseInLocation(historyTimestamp, value, time.Local)
}

func isoTimestamp(value string) (*string, error) {
	parsed, err := historyTime(value)
	if err != nil {
		return nil, err
	}
	formatted := parsed.Format(time.RFC3339)
	return &formatted, nil
}

type backupKey struct{ profile, kind string }

func indexHistory(history []db.SummaryRow) map[backupKey]db.SummaryRow {
	indexed := make(map[backupKey]db.SummaryRow, len(history))
	for _, row := range history {
		indexed[backupKey{row.Profile, row.BackupType}] = row
	}
	return indexed
}

func configuredStatus(names []string, history []db.SummaryRow, now time.Time, older time.Duration) ([]statusRow, error) {
	backups, err := configuredBackups(names)
	if err != nil {
		return nil, err
	}
	indexed := indexHistory(history)
	rows := []statusRow{}
	for _, key := range backups {
		profile, kind := key.profile, key.kind
		row := statusRow{Profile: profile, BackupType: kind, Result: "never run", Freshness: "no recorded success"}
		if entry, ok := indexed[key]; ok {
			attempt, err := isoTimestamp(entry.LatestAttempt)
			if err != nil {
				return nil, fmt.Errorf("invalid attempt timestamp for %s/%s: %w", profile, kind, err)
			}
			row.LatestAttempt, row.latestAttemptRaw, row.ExitCode = attempt, &entry.LatestAttempt, &entry.ExitCode
			row.Result = "succeeded"
			if entry.ExitCode == -1 {
				row.Result = "interrupted"
			} else if !rsyncstatus.BackupSucceeded(kind, entry.ExitCode) {
				row.Result = fmt.Sprintf("failed (exit %d)", entry.ExitCode)
			}
			if entry.LastSuccess != nil {
				success, err := historyTime(*entry.LastSuccess)
				if err != nil {
					return nil, fmt.Errorf("invalid success timestamp for %s/%s: %w", profile, kind, err)
				}
				formatted := success.Format(time.RFC3339)
				row.LastSuccess, row.lastSuccessRaw = &formatted, entry.LastSuccess
				row.Freshness = "not assessed"
				if older > 0 {
					row.Freshness = "current"
					if now.Sub(success) > older {
						row.Freshness = "stale"
					}
				}
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func configuredBackups(names []string) ([]backupKey, error) {
	var backups []backupKey
	for _, name := range names {
		for _, kind := range configuredKinds(name) {
			backups = append(backups, backupKey{name, kind})
		}
		companions, err := config.ProfileCompanions(name)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(companions, func(a, b config.Companion) int { return strings.Compare(a.ID, b.ID) })
		for _, companion := range companions {
			backups = append(backups, backupKey{name, db.CompanionBackupType(companion.ID)})
		}
	}
	if config.ProfileFlag == "" && viper.IsSet("mirror") {
		backups = append(backups, backupKey{db.MirrorProfile, "mirror"})
	}
	return backups, nil
}

func filterStatus(rows []statusRow, kind string) []statusRow {
	if kind == "" {
		return rows
	}
	filtered := []statusRow{}
	for _, row := range rows {
		if row.BackupType == kind || (kind == "companions" && strings.HasPrefix(row.BackupType, "companion/")) {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

func checkStatus(rows []statusRow) error {
	if len(rows) == 0 {
		return fmt.Errorf("no configured backups match the requested status check")
	}
	var unhealthy []string
	for _, row := range rows {
		if row.LastSuccess == nil || row.ExitCode == nil || !rsyncstatus.BackupSucceeded(row.BackupType, *row.ExitCode) || row.Freshness == "stale" {
			unhealthy = append(unhealthy, row.Profile+"/"+row.BackupType)
		}
	}
	if len(unhealthy) > 0 {
		return fmt.Errorf("backup status check failed: %s", strings.Join(unhealthy, ", "))
	}
	return nil
}

func printStatus(w io.Writer, report statusReport) {
	history := "History: " + report.DBPath
	if !report.DBExists {
		history += " (no backups recorded yet)"
	}
	if len(report.Backups) == 0 {
		fmt.Fprintln(w, "No configured backups.")
		fmt.Fprintln(w, history)
		return
	}
	profile := ""
	for i, row := range report.Backups {
		if i == 0 || row.Profile != profile {
			if i > 0 {
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "Profile: %s\n", row.Profile)
			profile = row.Profile
		}
		fmt.Fprintf(w, "\n  %s: %s\n", row.BackupType, row.Result)
		success := "Never recorded"
		if row.lastSuccessRaw != nil {
			success = printer.TimestampWithAge(*row.lastSuccessRaw)
		}
		fmt.Fprintf(w, "    Last success:   %s\n", success)
		// A successful latest attempt is already shown as the last success.
		// Keep failures visible even if they share a timestamp with a success.
		if row.latestAttemptRaw != nil {
			if row.Result != "succeeded" || row.lastSuccessRaw == nil || *row.latestAttemptRaw != *row.lastSuccessRaw {
				fmt.Fprintf(w, "    Latest attempt: %s\n", printer.TimestampWithAge(*row.latestAttemptRaw))
			}
		}
		if row.Freshness == "current" || row.Freshness == "stale" {
			fmt.Fprintf(w, "    Freshness:      %s\n", row.Freshness)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, history)
}
