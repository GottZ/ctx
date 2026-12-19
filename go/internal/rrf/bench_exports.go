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

import "github.com/GottZ/ctx/internal/promptguard"

// BenchBuildRerankJudgePrompt baut System- und User-Prompt des LLM-Judge
// (rerankJudgePrompt) — inklusive promptguard-Nonce und Budget-Pass, exakt
// wie in Produktion — und nennt, wie viele der Dokumente der Prompt zeigt
// (die ersten shown, #733). shown == 0: Rerank ruft den Judge nicht auf und
// gibt die Eingangsreihenfolge zurück. Die Zahl hängt nicht von der Nonce ab
// (feste Länge), ein zweiter Aufruf liefert dieselbe.
func BenchBuildRerankJudgePrompt(query string, docsToRerank []SearchResult) (system, user string, shown int) {
	system, user, shown, _ = rerankJudgePrompt(promptguard.NewNonce(), query, docsToRerank)
	return system, user, shown
}

// BenchParseRerankScores parst das Integer-Score-Array des Judge mit
// Längen-Match gegen expectedCount (rerank.go:349).
func BenchParseRerankScores(content string, expectedCount int) ([]float64, error) {
	return parseRerankScores(content, expectedCount)
}
