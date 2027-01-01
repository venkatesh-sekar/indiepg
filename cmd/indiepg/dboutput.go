package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbadmin"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// Failed writes are ignored throughout: by the time there is an answer, the work
// is done or refused, and the exit code says which.

func printJSON(w io.Writer, answer any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(answer)
}

// printText prints the answer for a person: the data on standard output, warnings
// and errors on standard error.
func printText[T any](c *dbCLI, env dbadmin.Envelope[T], data func(io.Writer, *T)) {
	out := &strings.Builder{}
	if env.DryRun {
		out.WriteString("Dry run, nothing was changed.\n")
	}
	if env.Data != nil {
		data(out, env.Data)
	}
	if len(env.Steps) > 0 {
		out.WriteString("Steps:\n")
		t := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		for _, s := range env.Steps {
			_, _ = fmt.Fprintf(t, "  %s\t%s\t%s\n", s.Status, s.Name, s.Detail)
		}
		_ = t.Flush()
	} else if env.OK && (env.Command == "db create" || env.Command == "db update" || env.Command == "db add-readonly") {
		out.WriteString("Everything is as asked for already.\n")
	}
	if env.DryRun && env.Confirm != nil {
		_, _ = fmt.Fprintf(out, "The real run needs --confirm %s: %s.\n", env.Confirm.Value, env.Confirm.Reason)
	}
	_, _ = io.WriteString(c.stdout, out.String())
	for _, w := range env.Warnings {
		_, _ = fmt.Fprintln(c.stderr, "Warning:", w)
	}
	if env.Error != nil {
		printProblem(c.stderr, env.Error)
	}
}

func printProblem(w io.Writer, p *dbadmin.Problem) {
	_, _ = fmt.Fprintln(w, "Error:", p.Message)
	if p.Hint != "" {
		_, _ = fmt.Fprintln(w, "Hint:", p.Hint)
	}
}

func messageOf(err error) string {
	return strings.TrimPrefix(err.Error(), string(core.CodeOf(err))+": ")
}

func hintOf(err error) string {
	var e *core.Error
	if errors.As(err, &e) {
		return e.Hint
	}
	return ""
}

func textList(w io.Writer, d *dbadmin.ListData) {
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(t, "NAME\tOWNER\tSTATE\tSIZE\tCONNECTIONS\tPOOLED")
	for _, db := range d.Databases {
		_, _ = fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%d\t%s\n",
			db.Name, db.Owner, db.State, size(db.SizeBytes), db.Connections, yesNo(db.Pooled))
	}
	_ = t.Flush()
}

func textDatabase(w io.Writer, d dbadmin.DatabaseView, conn dbadmin.Connection) {
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(name, value string) { _, _ = fmt.Fprintf(t, "%s\t%s\n", name, value) }
	row("Database:", d.Name)
	row("Owner:", d.Owner)
	row("State:", string(d.State))
	for _, l := range d.Logins {
		row("Login:", l.Name+" ("+l.Kind+")")
	}
	row("Port:", fmt.Sprint(conn.Port))
	pooler := "no"
	if d.Pooled && conn.PoolerPort != nil {
		pooler = fmt.Sprintf("port %d", *conn.PoolerPort)
		if conn.PoolSize != nil {
			pooler += fmt.Sprintf(", %d server connections per login", *conn.PoolSize)
		}
	}
	row("Pooler:", pooler)
	if d.State != dbmodel.StateAbsent {
		row("Size:", size(d.SizeBytes))
	}
	limit := "none"
	if d.ConnectionLimit >= 0 {
		limit = fmt.Sprint(d.ConnectionLimit)
	}
	row("Connection limit:", limit)
	if len(d.Extensions) > 0 {
		row("Extensions:", strings.Join(d.Extensions, ", "))
	}
	row("App can create schemas:", yesNo(d.AppSchemas))
	_ = t.Flush()
}

func textShow(w io.Writer, d *dbadmin.ShowData) {
	textDatabase(w, d.Database, d.Connection)
	if d.Backup.LastSuccessAt == nil {
		_, _ = fmt.Fprintln(w, "Last backup of the whole server: none recorded")
		return
	}
	kind := ""
	if d.Backup.LastType != nil {
		kind = " (" + *d.Backup.LastType + ")"
	}
	_, _ = fmt.Fprintf(w, "Last backup of the whole server: %s%s\n", d.Backup.LastSuccessAt.UTC().Format(time.RFC3339), kind)
}

func textCreate(w io.Writer, d *dbadmin.CreateData) {
	textDatabase(w, d.Database, d.Connection)
	textPool(w, d.Pool)
	textFile(w, d.CredentialsFile)
}

func textUpdate(w io.Writer, d *dbadmin.UpdateData) {
	textDatabase(w, d.Database, d.Connection)
	textPool(w, d.Pool)
}

func textReadonly(w io.Writer, d *dbadmin.ReadonlyData) {
	_, _ = fmt.Fprintf(w, "Read-only login %s for %s (pooler: %s)\n", d.Login, d.Database, yesNo(d.Pooled))
	textFile(w, d.CredentialsFile)
}

func textRotate(w io.Writer, d *dbadmin.RotateData) {
	_, _ = fmt.Fprintf(w, "Login %s (pooler: %s)\n", d.Login, yesNo(d.Pooled))
	if len(d.Databases) > 0 {
		_, _ = fmt.Fprintln(w, "Used for:", strings.Join(d.Databases, ", "))
	}
	if d.Sessions != nil {
		_, _ = fmt.Fprintf(w, "Open connections that keep working until they reconnect: %d\n", *d.Sessions)
	}
	textFile(w, d.CredentialsFile)
}

// textPool shows how the change moves the shares of all pooled databases.
func textPool(w io.Writer, p *pgbouncer.PoolPreview) {
	if p == nil {
		return
	}
	_, _ = fmt.Fprintln(w, "Server connections per login and database, now and after:")
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, db := range p.Databases {
		_, _ = fmt.Fprintf(t, "  %s\t%s\t%s\n", db.Name, share(db.Now), share(db.New))
	}
	_ = t.Flush()
}

func textFile(w io.Writer, file *string) {
	if file != nil {
		_, _ = fmt.Fprintf(w, "Passwords are saved in %s; move them to a safe place and delete the file.\n", *file)
	}
}

func share(n *int) string {
	if n == nil {
		return "-"
	}
	return fmt.Sprint(*n)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, i := float64(n)/unit, 0
	for ; value >= unit && i < 3; i++ {
		value /= unit
	}
	return fmt.Sprintf("%.1f %s", value, []string{"KiB", "MiB", "GiB", "TiB"}[i])
}
