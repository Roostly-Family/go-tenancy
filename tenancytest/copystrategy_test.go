package tenancytest

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/Roostly-Family/go-tenancy"
)

func TestCreateDatabaseSQL(t *testing.T) {
	for _, tc := range []struct {
		name, template string
		strategy       CopyStrategy
		want           string
	}{
		{"db", "", CopyStrategyDefault, `CREATE DATABASE "db"`},
		{"db", "tpl", CopyStrategyDefault, `CREATE DATABASE "db" TEMPLATE "tpl"`},
		{"db", "tpl", CopyStrategyWALLog, `CREATE DATABASE "db" TEMPLATE "tpl" STRATEGY WAL_LOG`},
		{"db", "tpl", CopyStrategyFileCopy, `CREATE DATABASE "db" TEMPLATE "tpl" STRATEGY FILE_COPY`},
		{`d"b`, `t"pl`, CopyStrategyFileCopy, `CREATE DATABASE "d""b" TEMPLATE "t""pl" STRATEGY FILE_COPY`},
	} {
		got, err := createDatabaseSQL(tc.name, tc.template, tc.strategy)
		if err != nil || got != tc.want {
			t.Errorf("createDatabaseSQL(%q, %q, %q) = %q, %v; want %q", tc.name, tc.template, tc.strategy, got, err, tc.want)
		}
	}
}

// fatalTB keeps what NewFromTemplate fails with. Reaching the server
// instead skips or fails with another message.
type fatalTB struct {
	testing.TB
	err error
}

func (tb *fatalTB) Fatalf(format string, args ...any) {
	tb.err = fmt.Errorf(format, args...)
	runtime.Goexit()
}

func (tb *fatalTB) Skip(args ...any) {
	tb.err = errors.New(fmt.Sprint(args...))
	runtime.Goexit()
}

func TestUnknownCopyStrategyIsRefused(t *testing.T) {
	const noServer = "postgres://nobody@127.0.0.1:1/postgres"
	for _, s := range []CopyStrategy{"FILE_COPY; SELECT 1", "file_copy", " WAL_LOG", "FILE_COPY OWNER postgres", "\x00"} {
		refused := func(where string, err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), "unknown copy strategy") {
				t.Errorf("%s with strategy %q: %v, want it refused as unknown", where, s, err)
			}
		}
		for _, template := range []string{"", "tpl"} {
			stmt, err := createDatabaseSQL("db", template, s)
			refused("createDatabaseSQL", err)
			if stmt != "" {
				t.Errorf("createDatabaseSQL with strategy %q returned %q beside its error", s, stmt)
			}
		}
		_, _, err := openDB(context.Background(), noServer, tenancy.Config{}, nil, "tpl", s)
		refused("openDB", err)
		tb := &fatalTB{TB: t}
		done := make(chan struct{})
		go func() {
			defer close(done)
			NewFromTemplate(tb, Template{Name: t.Name(), Strategy: s}, tenancy.Config{})
		}()
		<-done
		refused("NewFromTemplate", tb.err)
	}
}

func TestDefaultCopyStrategy(t *testing.T) {
	for _, tc := range []struct {
		version int
		fsync   bool
		want    CopyStrategy
	}{
		{149999, false, CopyStrategyDefault},
		{150000, false, CopyStrategyFileCopy},
		{190000, false, CopyStrategyFileCopy},
		{190000, true, CopyStrategyDefault},
	} {
		if got := defaultCopyStrategy(tc.version, tc.fsync); got != tc.want {
			t.Errorf("defaultCopyStrategy(%d, fsync %t) = %q, want %q", tc.version, tc.fsync, got, tc.want)
		}
	}
}
