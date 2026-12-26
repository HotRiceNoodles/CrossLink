package main

// `crosslink -partition-usage-logs` turns usage_logs into a table partitioned by month.
//
//	crosslink -partition-usage-logs -dry-run       # what is there and what would be done
//	crosslink -partition-usage-logs                # convert; usage_logs_legacy is kept
//	crosslink -partition-usage-logs -drop-legacy   # convert, and drop usage_logs_legacy once verified
//
// A fresh install is partitioned by migration 000150. This is for a usage_logs that already
// held rows when that migration ran: it leaves such a table alone, because copying the rows
// cannot be done inside a startup migration.
//
// It reads the same configuration as the server and never starts one. The gateway may keep
// running: the table is swapped in one short transaction, and the rows are then copied in
// batches, the cursor committed after each, so an interrupted conversion resumes where it
// stopped. Afterwards every gateway must be this build or later — an older one writes usage
// rows with ON CONFLICT (event_id), which a partitioned table cannot match. Going back to one
// takes migration 150's down, which merges the months back into a plain table.
//
// Why partition at all: raw_logs_days can only drop a month that is a partition of its own
// (internal/usagepart), and a query by time scans only the months it names.

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/usagepart"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const partitionUsageFlag = "-partition-usage-logs"

// partitionUsageLogsCommand runs when argv starts with the flag. It returns
// whether it did, and the exit code: 0 done, 1 failed, 2 wrong usage.
func partitionUsageLogsCommand(args []string) (bool, int) {
	if len(args) == 0 || (args[0] != partitionUsageFlag && args[0] != "--"+strings.TrimPrefix(partitionUsageFlag, "-")) {
		return false, 0
	}
	flags := flag.NewFlagSet(partitionUsageFlag, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	batchSize := flags.Int("batch-size", usagepart.DefaultBatchSize, "rows one copy statement moves")
	dryRun := flags.Bool("dry-run", false, "report what is there and what would be done; change nothing")
	dropLegacy := flags.Bool("drop-legacy", false, "drop usage_logs_legacy once every one of its rows is verified in the partitioned table")
	if err := flags.Parse(args[1:]); err != nil {
		return true, 2
	}
	opt := usagepart.ConvertOptions{BatchSize: *batchSize, DryRun: *dryRun, DropLegacy: *dropLegacy}
	if err := runPartitionUsageLogs(opt, os.Stdout); err != nil {
		slog.Error("partitioning usage_logs failed", "error", err)
		return true, 1
	}
	return true, 0
}

func runPartitionUsageLogs(opt usagepart.ConvertOptions, out io.Writer) error {
	cfg, err := config.Load("")
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	// A conversion counts and copies the whole table: every statement here
	// may run long, so it opens its pool without the statement cap. It runs
	// in the statistics time zone like the server's own connections: the
	// months it cuts are that zone's months.
	dia, err := dialect.NewUncapped(dialect.DBConfig{
		Driver:          cfg.Database.Driver,
		Host:            cfg.Database.Host,
		Port:            cfg.Database.Port,
		User:            cfg.Database.User,
		Password:        cfg.Database.Password,
		DBName:          cfg.Database.DBName,
		SSLMode:         cfg.Database.SSLMode,
		Timezone:        effectiveStatsTimezone(cfg),
		MaxOpenConns:    1,
		MaxIdleConns:    1,
		ConnMaxLifetime: cfg.Database.ConnMaxLifetime,
		ConnMaxIdleTime: cfg.Database.ConnMaxIdleTime,
	})
	if err != nil {
		return fmt.Errorf("create dialect: %w", err)
	}
	db, err := dia.InitDB()
	if err != nil {
		return fmt.Errorf("init database: %w", err)
	}
	defer func() { _ = dia.Shutdown(db) }()
	quietSQLLogging(db)

	if !opt.DryRun {
		opt.Progress = func(copied int64) { _, _ = fmt.Fprintf(out, "  copied %s rows so far\n", thousands(copied)) }
	}
	rep, err := usagepart.Convert(context.Background(), db, opt)
	// Said also when the conversion stopped: what changed before is the part
	// worth knowing then.
	writePartitionReport(out, rep, opt, err)
	return err
}

// quietSQLLogging keeps the database layer's own logging out of the command.
// The server's connections report every statement slower than 200ms with the
// whole statement in colour, which is right for a server and wrong here: a
// conversion's statements are long by design — each batch is one INSERT of
// thousands of rows — so every batch printed itself, burying the report. The
// command reports its own outcome, errors included.
func quietSQLLogging(db *gorm.DB) {
	db.Logger = gormlogger.Discard
}

// writePartitionReport says what the conversion found, and what it did or
// would do.
func writePartitionReport(out io.Writer, rep usagepart.ConvertReport, opt usagepart.ConvertOptions, stopped error) {
	const live, legacy = usagepart.Table, usagepart.LegacyTable
	l := rep.Layout
	switch {
	case !l.Exists:
		_, _ = fmt.Fprintf(out, "%s: no such table\n", live)
		return
	case rep.AlreadyDone:
		_, _ = fmt.Fprintf(out, "%s is partitioned by month and nothing is left to copy: nothing to do\n", live)
		return
	case !rep.Swapped && stopped != nil:
		// It stopped before the table was swapped: the table is as it was.
		_, _ = fmt.Fprintf(out, "%s is a plain table and is left as it is\n", live)
		return
	}

	// What was found. On a resumed conversion the rows are those of the old
	// table, the ones copied by an earlier run included.
	if l.Partitioned {
		_, _ = fmt.Fprintf(out, "%s: found partitioned by month, with %s still there\n", live, legacy)
		_, _ = fmt.Fprintf(out, "  %s rows in %s", thousands(rep.Rows), legacy)
	} else {
		_, _ = fmt.Fprintf(out, "%s: found a plain table\n", live)
		_, _ = fmt.Fprintf(out, "  %s rows", thousands(rep.Rows))
	}
	if !rep.From.IsZero() {
		_, _ = fmt.Fprintf(out, ", created_at from %s to %s", rep.From.UTC().Format(time.DateTime), rep.Until.UTC().Format(time.DateTime))
	}
	_, _ = fmt.Fprintf(out, "\n  month partitions: %s\n", describeMonths(rep.Months))
	// Where a month starts is the statistics time zone's say: it is chosen once,
	// at first-time setup.
	zoneVerb := "cut"
	if opt.DryRun && !l.Partitioned {
		zoneVerb = "would be cut"
	}
	_, _ = fmt.Fprintf(out, "  months %s in the time zone %s\n", zoneVerb, rep.Zone)

	switch {
	case opt.DryRun:
		if l.Partitioned {
			_, _ = fmt.Fprintf(out, "would copy the rows of %s that are not in %s yet, %d at a time, then verify them\n", legacy, live, opt.BatchSize)
		} else {
			_, _ = fmt.Fprintf(out, "would replace the table with a partitioned one in one transaction,\n"+
				"  then copy its rows into it %d at a time and verify them; the rows would stay in %s\n", opt.BatchSize, legacy)
		}
		if opt.DropLegacy {
			_, _ = fmt.Fprintf(out, "%s would be dropped once every row is verified\n", legacy)
		} else {
			_, _ = fmt.Fprintf(out, "%s would be kept (run with -drop-legacy to have it dropped instead)\n", legacy)
		}
	case stopped != nil:
		_, _ = fmt.Fprintf(out, "  stopped after copying %s rows: %v\n", thousands(rep.Copied), stopped)
		_, _ = fmt.Fprintf(out, "  %s is partitioned now and takes every new row; the rows not copied yet are still in %s.\n"+
			"  Run the command again to resume\n", live, legacy)
	default:
		_, _ = fmt.Fprintf(out, "  copied %s rows; every row of %s is in %s\n", thousands(rep.Copied), legacy, live)
		if rep.LegacyKept {
			_, _ = fmt.Fprintf(out, "  %s is kept: drop it once you have looked at it (DROP TABLE %s)\n", legacy, legacy)
		} else {
			_, _ = fmt.Fprintf(out, "  %s is dropped\n", legacy)
		}
	}
}

// describeMonths names the month partitions, the first and the last when
// there are several.
func describeMonths(months []usagepart.Month) string {
	switch len(months) {
	case 0:
		return "none"
	case 1:
		return months[0].Partition()
	}
	return fmt.Sprintf("%s … %s (%d)", months[0].Partition(), months[len(months)-1].Partition(), len(months))
}

// thousands is a count with its thousands separated.
func thousands(n int64) string {
	digits := fmt.Sprintf("%d", n)
	var out []byte
	for i := 0; i < len(digits); i++ {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, digits[i])
	}
	return string(out)
}
