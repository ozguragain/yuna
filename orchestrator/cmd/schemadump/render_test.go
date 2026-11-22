package main

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func fixture() catalog {
	return catalog{
		Database: "company",
		Tables: []table{
			{Name: "customers", Comment: "Müşteriler", Columns: []column{
				{Name: "id", Type: "integer", PK: true},
				{Name: "email", Type: "character varying(255)", Nullable: true, Comment: "E-posta"},
			}},
			{Name: "orders", Comment: "Siparişler", Columns: []column{
				{Name: "id", Type: "bigint", PK: true},
				{Name: "customer_id", Type: "integer", FK: &foreignKey{Table: "customers", Column: "id"}},
			}},
		},
	}
}

func decode(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	return out
}

func TestRenderIsByteIdenticalForTheSameSchema(t *testing.T) {
	at := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)

	first, err := render(fixture(), at)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	second, err := render(fixture(), at)
	if err != nil {
		t.Fatalf("render: %v", err)
	}

	if string(first) != string(second) {
		t.Fatal("two dumps of the same schema differ")
	}
}

func TestFingerprintIgnoresTheTimestamp(t *testing.T) {
	early, _ := render(fixture(), time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC))
	late, _ := render(fixture(), time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))

	a, b := decode(t, early), decode(t, late)
	if a["generated_at"] == b["generated_at"] {
		t.Fatal("fixture timestamps should differ")
	}
	if a["fingerprint"] != b["fingerprint"] {
		t.Fatalf("fingerprint changed with the clock: %v vs %v", a["fingerprint"], b["fingerprint"])
	}
}

func TestFieldsMatchThePythonContract(t *testing.T) {
	// The loader in app/rag/schema.py rejects unknown fields, so a key added here
	// must be a version bump, not a silent drift.
	body, err := render(fixture(), time.Now())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	out := decode(t, body)

	if got, want := sortedKeys(out), []string{"fingerprint", "generated_at", "source", "tables", "version"}; !slices.Equal(got, want) {
		t.Fatalf("top-level keys: %v, want %v", got, want)
	}
	if out["version"] != float64(contractVersion) {
		t.Fatalf("version: %v", out["version"])
	}
	if out["fingerprint"] == "" {
		t.Fatal("fingerprint: empty")
	}

	table := out["tables"].([]any)[1].(map[string]any)
	if got, want := sortedKeys(table), []string{"columns", "comment", "name"}; !slices.Equal(got, want) {
		t.Fatalf("table keys: %v, want %v", got, want)
	}
	withFK := table["columns"].([]any)[1].(map[string]any)
	if got, want := sortedKeys(withFK), []string{"comment", "fk", "name", "nullable", "pk", "type"}; !slices.Equal(got, want) {
		t.Fatalf("column keys: %v, want %v", got, want)
	}
	if fk := withFK["fk"].(map[string]any); fk["table"] != "customers" || fk["column"] != "id" {
		t.Fatalf("fk: %v", fk)
	}

	noFK := out["tables"].([]any)[0].(map[string]any)["columns"].([]any)[0].(map[string]any)
	if noFK["fk"] != nil {
		// null, not omitted: the Python model has fk: ForeignKey | None = None.
		t.Fatalf("fk should be null, got %v", noFK["fk"])
	}
}

func TestEmptyCatalogRendersAnEmptyArray(t *testing.T) {
	body, err := render(catalog{Database: "company"}, time.Now())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if tables, ok := decode(t, body)["tables"].([]any); !ok || len(tables) != 0 {
		t.Fatalf("tables: want [], got %v", decode(t, body)["tables"])
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
