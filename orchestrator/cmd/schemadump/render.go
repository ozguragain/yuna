package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

const contractVersion = 1

type foreignKey struct {
	Table  string `json:"table"`
	Column string `json:"column"`
}

type column struct {
	Name     string      `json:"name"`
	Type     string      `json:"type"`
	Nullable bool        `json:"nullable"`
	PK       bool        `json:"pk"`
	FK       *foreignKey `json:"fk"`
	Comment  string      `json:"comment"`
}

type table struct {
	Name    string   `json:"name"`
	Comment string   `json:"comment"`
	Columns []column `json:"columns"`
}

type source struct {
	Database string `json:"database"`
	Schema   string `json:"schema"`
	Tool     string `json:"tool"`
}

type dump struct {
	Version     int     `json:"version"`
	GeneratedAt string  `json:"generated_at"`
	Source      source  `json:"source"`
	Fingerprint string  `json:"fingerprint"`
	Tables      []table `json:"tables"`
}

func render(c catalog, now time.Time) ([]byte, error) {
	tables := c.Tables
	if tables == nil {
		tables = []table{}
	}
	d := dump{
		Version:     contractVersion,
		GeneratedAt: now.UTC().Format(time.RFC3339),
		Source:      source{Database: c.Database, Schema: sourceSchema, Tool: sourceTool},
		Tables:      tables,
	}
	sum, err := fingerprint(d)
	if err != nil {
		return nil, err
	}
	d.Fingerprint = sum

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		return nil, fmt.Errorf("encode: %w", err)
	}
	return buf.Bytes(), nil
}

// fingerprint hashes the file without the fields that change per run, so two
// dumps of the same schema differ only in generated_at.
func fingerprint(d dump) (string, error) {
	d.GeneratedAt = ""
	d.Fingerprint = ""
	body, err := json.Marshal(d)
	if err != nil {
		return "", fmt.Errorf("fingerprint: %w", err)
	}
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
