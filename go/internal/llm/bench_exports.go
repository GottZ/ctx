// bench_exports.go — Bench-Export-Shims für ctx-goldbench.
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
//
// Diese Datei enthält AUSSCHLIESSLICH exportierte Accessoren auf unexportierte
// Prompts, Builder und Parser dieses Pakets für den Benchmark-Harness
// (internal/goldbench, cmd/ctx-goldbench). Kein Verhaltens-Diff, keine
// Signaturänderung an Bestehendem.
//
// Source: https://github.com/GottZ/ctx
package llm

import "time"

// BenchTemporalPromptTemplate liefert das System-Prompt-Template der
// query-temporal-Pipeline (temporal.go:89). Der %s-Platzhalter wird — wie in
// NormalizeTemporal (temporal.go:252) — mit BenchBuildCalendar gefüllt.
func BenchTemporalPromptTemplate() string { return temporalPromptTemplate }

// BenchBuildCalendar baut den dynamischen V2-Kalender der query-temporal-
// Pipeline (temporal.go:119).
func BenchBuildCalendar(now time.Time) string { return buildCalendar(now) }

// BenchParseTemporalResponse parst eine query-temporal-Antwort inkl.
// Fence-Stripping und DimensionWeights-Derivation (temporal.go:282); today ist
// der Tag des Kalenders im Prompt (BenchBuildCalendar).
// Rückgabe (nil, nil) = valide Antwort ohne temporale Referenzen.
func BenchParseTemporalResponse(raw, query string, today time.Time) (*TemporalResult, error) {
	return parseTemporalResponse(raw, query, today)
}

// BenchClassifySystemPrompt liefert den System-Prompt der
// sensitivity-audit-Pipeline (classify.go:43).
func BenchClassifySystemPrompt() string { return classifySystemPrompt }

// BenchBuildClassifyUser baut die User-Message einer Audit-Frage
// (classify.go:151) — Frage + Separator + promptguard-gewrappter Block.
func BenchBuildClassifyUser(question, title, content string) string {
	return buildClassifyUser(question, title, content)
}

// BenchTranslationSystemPromptVariant liefert den System-Prompt der
// query-translate-Pipeline (translate.go) in der Fassung variant
// (prompts.RegisterVariant, "" = der Body selbst): den Text, den eine Zeile
// bekommt, die diese Fassung in model_map prompts wählt. ok=false, wenn der
// Body die Fassung nicht hat.
func BenchTranslationSystemPromptVariant(variant string) (string, bool) {
	if variant == "" {
		return translationSystemPrompt, true
	}
	s, ok := translationVariants.Systems[variant]
	return s, ok
}

// BenchValidateTranslation prüft die Sicherheits-Constraints einer
// Übersetzung wie TranslateQuery (translate.go:137).
func BenchValidateTranslation(translated, original string) bool {
	return validateTranslation(translated, original)
}

// BenchStripSQLMeta wendet denselben SQL-Metazeichen-Stripper an, den
// TranslateQuery VOR validateTranslation ausführt (translate.go:54,126).
func BenchStripSQLMeta(s string) string { return sqlStripper.Replace(s) }
