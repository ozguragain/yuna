package dbexec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

const maxRetryErrorRunes = 400

// IsRetryable reports whether err is a PostgreSQL SQLSTATE error that an LLM
// can reasonably fix on a single previous_attempt retry. Permission errors
// (42501/25006), timeouts (57014/DeadlineExceeded) and transport failures are
// never retryable.
func IsRetryable(err error) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "42601", // syntax_error
		"42703", // undefined_column
		"42P01", // undefined_table
		"42883", // undefined_function
		"42803", // grouping_error
		"42P10", // invalid_column_reference
		"42804", // datatype_mismatch
		"42702", // ambiguous_column
		"22007", // invalid_datetime_format
		"22008", // datetime_field_overflow
		"22P02", // invalid_text_representation
		"22012", // division_by_zero
		"22003": // numeric_value_out_of_range
		return true
	default:
		return false
	}
}

// FormatErrorForRetry returns a concise, DSN-free PostgreSQL error summary
// suitable for ai-engine's previous_attempt.error field.
func FormatErrorForRetry(err error) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		detail := truncateInline(pgErr.Message, maxRetryErrorRunes)
		if detail != "" {
			return fmt.Sprintf("PostgreSQL %s: %s", pgErr.Code, detail)
		}
		return fmt.Sprintf("PostgreSQL %s", pgErr.Code)
	}
	return truncateInline(err.Error(), maxRetryErrorRunes)
}

func truncateInline(s string, limit int) string {
	clean := strings.Join(strings.Fields(s), " ")
	clean = strings.ReplaceAll(clean, "```", "'''")
	if limit <= 0 || utf8.RuneCountInString(clean) <= limit {
		return clean
	}
	runes := []rune(clean)
	if limit == 1 {
		return "…"
	}
	return string(runes[:limit-1]) + "…"
}
