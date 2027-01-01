package admin

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

// PostgreSQL copies every new database from template1, and refuses while anybody
// is connected to it. Another template is no way out: extensions and settings
// that somebody put into template1 on purpose would be missing in the new
// database, and nobody would be told. So indiepg waits a moment and then says
// who is in the way.

// ObjectInUse is the SQLSTATE with which PostgreSQL refuses to copy a database
// that somebody is connected to. Its text depends on the server's language.
const ObjectInUse = "55006"

const (
	// templateWait is how long CreateFromTemplate tries. PostgreSQL itself waits
	// 5 seconds within each attempt.
	templateWait  = 30 * time.Second
	templatePause = time.Second
	// templateSessionsShown bounds how many connections an error names.
	templateSessionsShown = 5
)

// TemplateSessionsSQL reads who keeps template1 busy, as one JSON array of
// TemplateSession. Only a superuser sees everything in it.
const TemplateSessionsSQL = `SELECT coalesce(json_agg(s ORDER BY s.since), '[]') FROM (
  SELECT usename AS login, application_name AS application, host(client_addr) AS address, pid,
    to_char(backend_start AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI') AS since
  FROM pg_catalog.pg_stat_activity
  WHERE datname = 'template1' AND pid <> pg_catalog.pg_backend_pid() AND backend_type <> 'autovacuum worker'
  UNION ALL
  SELECT owner, 'prepared transaction ' || gid, NULL, 0, to_char(prepared AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI')
  FROM pg_catalog.pg_prepared_xacts WHERE database = 'template1') s`

// TemplateSession is one connection to template1.
type TemplateSession struct {
	Login       string `json:"login"`
	Application string `json:"application"`
	Address     string `json:"address"`
	PID         int    `json:"pid"`
	Since       string `json:"since"`
}

func (t TemplateSession) String() string {
	login := "a server process"
	if t.Login != "" {
		login = fmt.Sprintf("login %q", t.Login)
	}
	var about []string
	if t.Application != "" {
		about = append(about, fmt.Sprintf("%q", t.Application))
	}
	if t.Address != "" {
		about = append(about, "from "+t.Address)
	} else {
		about = append(about, "from this server")
	}
	if t.PID != 0 {
		about = append(about, fmt.Sprintf("process %d", t.PID))
	}
	return login + " (" + strings.Join(append(about, "since "+t.Since+" UTC"), ", ") + ")"
}

// CreateFromTemplate runs create, which holds one CREATE DATABASE without a
// TEMPLATE. While inUse recognises its error as ObjectInUse it is run again, and
// after templateWait the error names the connections that sessions finds.
func CreateFromTemplate(ctx context.Context, database string, create func() error, inUse func(error) bool,
	sessions func() ([]TemplateSession, error),
) error {
	deadline := time.Now().Add(templateWait)
	for {
		err := create()
		if err == nil || !inUse(err) {
			return err
		}
		if time.Now().Add(templatePause).Before(deadline) {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(templatePause):
				continue
			}
		}
		who := "PostgreSQL did not say who"
		if found, lookErr := sessions(); lookErr == nil && len(found) > 0 {
			who = templateUsers(found)
		}
		return (&core.Error{
			Code: oplock.CodeBusy,
			Message: fmt.Sprintf("database %q was not created: PostgreSQL copies new databases from template1 "+
				"and cannot do that while somebody is connected to it: %s; "+
				"close these connections or point them at another database, then try again", database, who),
			Hint: "to see them again: SELECT * FROM pg_stat_activity WHERE datname = 'template1'",
		}).Wrap(err)
	}
}

func templateUsers(found []TemplateSession) string {
	names := make([]string, 0, templateSessionsShown+1)
	for i, s := range found {
		if i == templateSessionsShown {
			names = append(names, fmt.Sprintf("and %d more", len(found)-i))
			break
		}
		names = append(names, s.String())
	}
	return strings.Join(names, ", ")
}
