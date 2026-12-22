package cmd

import (
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/sglavoie/dev-helpers/go/goback/pkg/db"
	"github.com/sglavoie/dev-helpers/go/goback/pkg/rsyncstatus"
)

type backupAges struct {
	previous  map[backupKey]db.SummaryRow
	completed map[backupKey]bool
	err       error
}

// Capture the previous successes before this run replaces them in the summary.
func readBackupAges() backupAges {
	history, err := db.ReadSummary()
	return backupAges{previous: indexHistory(history), completed: make(map[backupKey]bool), err: err}
}

func (a backupAges) print(w io.Writer, profiles []string) {
	if len(a.completed) == 0 {
		return
	}
	backups, err := configuredBackups(profiles)
	if err != nil {
		fmt.Fprintf(w, "Warning: cannot list configured backups: %v\n", err)
		return
	}
	if a.err != nil {
		fmt.Fprintf(w, "Warning: backup history unavailable: %v\n", a.err)
		return
	}

	now := time.Now()
	fmt.Fprintln(w, "\nDays since last successful backup")
	for _, key := range backups {
		last := a.previous[key].LastSuccess
		age := "Never recorded"
		if a.completed[key] {
			age = "0 days"
			if last != nil {
				age += " (previous: " + daysSince(*last, now) + ")"
			}
		} else if last != nil {
			age = daysSince(*last, now)
		}
		fmt.Fprintf(w, "  %s/%s: %s\n", key.profile, key.kind, age)
	}
}

func printLastAttemptAges(w io.Writer, profile string) error {
	history, err := db.ReadSummary()
	if err != nil {
		return fmt.Errorf("read backup history: %w", err)
	}
	if profile != "" {
		history = slices.DeleteFunc(history, func(row db.SummaryRow) bool { return row.Profile != profile })
	}
	if len(history) == 0 {
		fmt.Fprintln(w, "No backups data found")
		return nil
	}

	now := time.Now()
	fmt.Fprintln(w, "Days since last backup attempt")
	for _, row := range history {
		name := row.BackupType
		if row.Profile != "" {
			name = row.Profile + "/" + name
		}
		age := daysSince(row.LatestAttempt, now)
		if !rsyncstatus.BackupSucceeded(row.BackupType, row.ExitCode) {
			result := "failed"
			if row.ExitCode == -1 {
				result = "interrupted"
			}
			success := "Never recorded"
			if row.LastSuccess != nil {
				success = daysSince(*row.LastSuccess, now)
			}
			age += fmt.Sprintf(" (%s, last success: %s)", result, success)
		}
		fmt.Fprintf(w, "  %s: %s\n", name, age)
	}
	return nil
}

func daysSince(timestamp string, now time.Time) string {
	last, err := historyTime(timestamp)
	if err != nil || last.After(now) {
		return "unknown age"
	}
	days := int(now.Sub(last) / (24 * time.Hour))
	if days == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", days)
}
