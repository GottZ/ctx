// Package rrf — the retrieval pipeline of ctx: it drives the SQL-side 4-arm
// RRF fusion (ctx_rrf) through a strategy selector and applies the post-RRF
// stages — temporal gravity, dream-graph expansion, cluster boost, rerank.
//
// bench_exports.go — Bench-Export-Shims für ctx-goldbench.
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
//
// Diese Datei enthält AUSSCHLIESSLICH exportierte Accessoren auf unexportierte
// Prompts, Builder und Parser dieses Pakets für den Benchmark-Harness
// (internal/goldbench, cmd/ctx-goldbench). Kein Verhaltens-Diff, keine
// Signaturänderung an Bestehendem.
//
// Source: https://github.com/GottZ/ctx
package rrf

import "strings"

// BenchBuildRerankJudgePrompt baut System- und User-Prompt des LLM-Judge
// (rerank.go:205) — inklusive promptguard-Nonce, exakt wie in Produktion.
func BenchBuildRerankJudgePrompt(query string, docsToRerank []SearchResult) (system, user string) {
	return buildRerankJudgePrompt(query, docsToRerank)
}

// BenchRerankJudgeShown zählt die Dokumente, die ein User-Prompt des Judge
// zeigt: die ersten so vielen der übergebenen (Budget-Pass, #733). Gezählt
// werden die Öffnungsmarken der Dokument-Blöcke; Titel, Kategorie, Inhalt
// und Query laufen durch den XML-Escape und können keine fälschen. 0: der
// Prompt zeigt keines, Rerank ruft den Judge nicht auf und gibt die
// Eingangsreihenfolge zurück.
func BenchRerankJudgeShown(user string) int {
	return strings.Count(user, `kind="`+rerankDocKind+`"`)
}

// BenchParseRerankScores parst das Integer-Score-Array des Judge mit
// Längen-Match gegen expectedCount (rerank.go:349).
func BenchParseRerankScores(content string, expectedCount int) ([]float64, error) {
	return parseRerankScores(content, expectedCount)
}
