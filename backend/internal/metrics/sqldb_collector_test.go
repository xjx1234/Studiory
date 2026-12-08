package metrics

import (
	"database/sql"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/prometheus/client_golang/prometheus"
)

func TestSQLDBCollectorExposesMaxOpen(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://user:pass@127.0.0.1:1/app?sslmode=disable")
	if err != nil {
		t.Fatalf("open database handle: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(7)

	reg := prometheus.NewRegistry()
	prometheus.WrapRegistererWith(prometheus.Labels{"impl": "bun"}, reg).
		MustRegister(NewSQLDBCollector(db))

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != "database_sql_max_open_connections" {
			continue
		}
		metrics := mf.GetMetric()
		if len(metrics) != 1 {
			t.Fatalf("max open metrics = %d, want 1", len(metrics))
		}
		if got := metrics[0].GetGauge().GetValue(); got != 7 {
			t.Fatalf("max open = %v, want 7", got)
		}
		for _, label := range metrics[0].GetLabel() {
			if label.GetName() == "impl" {
				if got := label.GetValue(); got != "bun" {
					t.Fatalf("impl label = %q, want bun", got)
				}
				return
			}
		}
		t.Fatal("impl label not found")
	}
	t.Fatal("database_sql_max_open_connections not gathered")
}
