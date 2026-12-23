//go:build aidev

package main

import (
	"strings"
	"testing"

	"dental-server/internal/config"
)

func TestRialsFromToman(t *testing.T) {
	for text, want := range map[string]int64{"100000": 1_000_000, "0.1": 1, "12.5": 125, "0": 0} {
		if got, err := rialsFromToman(text); err != nil || got != want {
			t.Errorf("%q = %d, %v; want %d", text, got, err, want)
		}
	}
	for _, text := range []string{"", "-1", "0.01", "1e5", "1/2", "100,000", "123456789", ".5", "5."} {
		if got, err := rialsFromToman(text); err == nil {
			t.Errorf("%q = %d, want an error", text, got)
		}
	}
}

func TestCheckAiDevConfig(t *testing.T) {
	// Nothing from outside may decide the test.
	for _, name := range []string{"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGSERVICE", "PGSERVICEFILE", "PGPASSFILE", "PGSSLMODE", "PGTARGETSESSIONATTRS"} {
		t.Setenv(name, "")
	}
	const good = "postgres://dental_app:canary-pw@127.0.0.1:5432/dental_gateway"
	for _, test := range []struct {
		url, addr, migration string
		ok                   bool
	}{
		{good, "127.0.0.1:8090", "", true},
		{good, "[::1]:8090", "", true},
		// The trial's own PostgreSQL has another port.
		{strings.Replace(good, "5432", "55432", 1), "127.0.0.1:8090", "", true},
		{"postgres://dental_app:canary-pw@localhost/dental_gateway?sslmode=prefer", "localhost:8090", "", true},
		{"host=127.0.0.1 user=dental_app password=canary-pw dbname=dental_gateway", "127.0.0.1:8090", "", true},
		{good, ":8080", "", false},
		{good, "0.0.0.0:8080", "", false},
		{good, "192.168.1.5:8080", "", false},
		{good, "", "", false},
		{good, "127.0.0.1:8090", good, false},
		{strings.Replace(good, "dental_gateway", "dental", 1), "127.0.0.1:8090", "", false},
		{strings.Replace(good, "dental_gateway", "dental_test", 1), "127.0.0.1:8090", "", false},
		{strings.Replace(good, "dental_gateway", "dental_gateway2", 1), "127.0.0.1:8090", "", false},
		{strings.Replace(good, "dental_gateway", "DENTAL_GATEWAY", 1), "127.0.0.1:8090", "", false},
		{strings.Replace(good, "/dental_gateway", "", 1), "127.0.0.1:8090", "", false},
		{strings.Replace(good, "dental_app", "postgres", 1), "127.0.0.1:8090", "", false},
		{strings.Replace(good, "127.0.0.1", "db.example.com", 1), "127.0.0.1:8090", "", false},
		{strings.Replace(good, "127.0.0.1:5432", "127.0.0.1:5432,10.0.0.7:5432", 1), "127.0.0.1:8090", "", false},
		{good + "?host=10.0.0.7", "127.0.0.1:8090", "", false},
		{good + "?dbname=dental", "127.0.0.1:8090", "", false},
		{"postgres://dental_app:canary-pw@127.0.0.1:notaport/dental_gateway", "127.0.0.1:8090", "", false},
	} {
		_, err := checkAiDevConfig(config.Config{DatabaseURL: test.url, Addr: test.addr, MigrationDatabaseURL: test.migration})
		if (err == nil) != test.ok {
			t.Errorf("%s with ADDR %q: error %v", test.url, test.addr, err)
		}
		if err != nil && strings.Contains(err.Error(), "canary") {
			t.Errorf("the error shows the password: %v", err)
		}
	}
}
