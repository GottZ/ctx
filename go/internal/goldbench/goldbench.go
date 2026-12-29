// Package goldbench ist der Benchmark-Harness für die ctx-LLM-Pipelines.
//
// Der Harness „mockt ctx": Er spielt die echten ctx-System-Prompts und
// Prompt-Builder (über die bench_exports.go-Shims der jeweiligen Pakete)
// gegen ein beliebiges OpenAI-kompatibles Modell ab, parst die Antworten mit
// den ctx-treuen Parsern und scored gegen Gold-Daten
// (ctx-bench-Repo data/*.jsonl, 12 Achsen). Zweck: Modelle auf ihre Eignung
// für die einzelnen ctx-LLM-Rollen prüfen.
//
// Mock-Treue: Jede Abweichung vom Original ist am Ort der Abweichung als
// Kommentar mit file:line-Quelle dokumentiert (Suchanker: "ABWEICHUNG").
//
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package goldbench

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/jsonl"
)

// Axes ist die kanonische Achsen-Liste — ein Eintrag pro Gold-Datei.
var Axes = []string{
	"cluster-label",
	"keywords",
	"links",
	"recurrence",
	"rerank",
	"sensitivity",
	"synthesis",
	"tagging",
	"temporal-block",
	"temporal-query",
	"title",
	"translate",
}

// Case ist ein einzelner Gold-Fall (Zeile einer *.jsonl-Datei). Input und
// Gold bleiben roh — die Achsen-Runner dekodieren ihr eigenes Schema.
type Case struct {
	ID           string          `json:"id"`
	Axis         string          `json:"axis"`
	Input        json.RawMessage `json:"input"`
	Gold         json.RawMessage `json:"gold"`
	LabelQuality string          `json:"label_quality"`
	Source       string          `json:"source"`
	License      string          `json:"license"`
	// Sensitivity ist die Stufe des Falltexts (public | internal | personal |
	// credentials); leer gilt Config.Sensitivity.
	Sensitivity backends.Sensitivity `json:"sensitivity,omitempty"`
}

// Config steuert einen Benchmark-Lauf. Die Felder spiegeln die CLI-Flags von
// cmd/ctx-goldbench.
type Config struct {
	DataDir     string   // Verzeichnis der *.jsonl-Gold-Dateien
	Endpoint    string   // OpenAI-kompatible Basis-URL oder volle /chat/completions-URL
	Model       string   // Modellname für den Request-Body
	APIKey      string   // optionaler Bearer-Token
	Axes        []string // zu fahrende Achsen (Teilmenge von Axes)
	N           int      // Limit pro Achse, 0 = alle Fälle
	Concurrency int      // parallele LLM-Calls
	DryRun      bool     // kein HTTP; Scorer sehen leere Outputs
	Seed        int64    // deterministisches Case-Sampling + Request-Seed
	TimeoutSec  int      // HTTP-Timeout pro Call in Sekunden
	Verbose     bool     // per_case-Ergebnisse in den Report aufnehmen
	GitRev      string   // Env-Stamp: git-Revision des Baus
	ServerNote  string   // freier Provenienz-Text (Server-Flags/Build) für den Env-Stamp
	// MaxTokensMult skaliert das per-Achse-max_tokens-Budget (Default 1 =
	// pipeline-treu). >1 ist eine DOKUMENTIERTE Abweichung für Reasoning-
	// Modelle, deren Denk-Tokens das Antwort-Budget verbrauchen — Scores
	// sind nur zwischen Läufen mit gleichem Multiplikator vergleichbar.
	MaxTokensMult float64
	// ExtraBody: JSON-Objekt, das in jeden Chat-Request gemerged wird
	// (Lücken-Füller, Struct-Felder gewinnen) — z. B. chat_template_kwargs
	// für Thinking-Schalter oder nicht-portable Sampler (top_k bei vLLM).
	// Wandert in den EnvStamp (Provenienz).
	ExtraBody string
	// TempOverride ersetzt die per-Achse-Pipeline-Temperaturen durch einen
	// festen Wert (<0 = aus). DOKUMENTIERTE Abweichung von der Mock-Treue
	// („modellkarten-purer" Lauf: misst das Modell, nicht die Pipeline).
	TempOverride float64
	// DumpOutputs schreibt die rohen Modell-Antworten als JSONL
	// ({axis, id, outputs}) an den angegebenen Pfad (leer = aus). Entkoppelt
	// Generierung (GPU, einmal) von Scoring (offline, iterierbar) — die
	// Grundlage für Judge- und Retrieval-Re-Scoring ohne neuen Serving-Lauf
	// (Bias-Audit 2026-08-17). Seit Dump-v2 (design/02 §3.3) trägt jede
	// Zeile zusätzlich system/user/params/usage je Request-Slot und den
	// gen-Stempel — Volltext-Prompt-Träger, Datei daher immer 0600.
	DumpOutputs string
	// Samples (KW4, design/02 §4.4): Anzahl Samples je Request (Default/0/1 =
	// eins). Sample 0 bleibt der bisherige Request (Client-Seed), Sample s>0
	// trägt Seed+s; temp-0-Requests werden NICHT mehrfach gebaut (Skip beim
	// Request-Bau — deterministisch, wäre nur Duplikat). outputs/usage bleiben
	// flach (Sample 0 — Scorer und Bestands-Reader unberührt), alle Samples
	// landen im Dump als samples/samples_usage-Matrizen [Request][Sample].
	Samples int
	// DumpAppend (KW3, design/02 §4.3): statt End-of-Run-Dump schreibt jeder
	// Worker den fertigen Fall SOFORT (mutex-serialisiert, O_APPEND) in
	// DumpOutputs; vor dem Lauf wird die bestehende Datei gelesen — schon
	// gedumpte Fälle (axis,id) werden weder neu gecallt noch neu geschrieben
	// (Wiederaufnahme nach Abbruch = identischer Aufruf), ihr Output geht in
	// den Report ein. Stamp-Resume-Gate: weicht der gen-Stempel der Datei vom
	// Live-GenStamp ab ⇒ Abbruch statt Append. Erfordert DumpOutputs UND
	// GenStamp (ohne Stempel gäbe es kein Gate); im Dry-Run wird NIE
	// geschrieben (Datei bleibt unberührt).
	DumpAppend bool
	// GenStamp stempelt jede Dump-Zeile mit der erzeugenden Engine
	// (Engine, Version, Image-Digest, Template-Hash) — Homogenitäts-Beleg des
	// Korpus (design/02 §5.4). nil = kein Stempel (v1-kompatible Zeile).
	GenStamp *GenStamp
	// SpecConfig ist die strukturierte Spec-Provenienz des Laufs (-spec-config,
	// design/04 §3.3); Drafter-SHA vom Aufrufer via ResolveDrafterSHA
	// verifiziert. nil = kein Stempel (v4-Protokoll-Lauf).
	SpecConfig *SpecConfig
	// WriteGates sind die Schreib-Gates, bei denen die Decide-Achsen werten
	// und die Achsen links und recurrence ihre …_gated-Werte bilden
	// (-write-gates, ParseWriteGates): eine Messung mit anderen Werten als den
	// Registry-Defaults, im Report-Env gestempelt. nil = die eingebauten
	// Gates (dream.DefaultWriteGates), kein Stempel im Report.
	WriteGates *dream.WriteGates
	// PromptVariants sind die Prompt-Fassungen (-prompts, ParsePromptVariants):
	// Body-ID → Fassung, dasselbe Objekt wie prompts eines model_map-Eintrags.
	// nil = jede Achse sendet den Body, kein Stempel im Report.
	PromptVariants map[string]string
	// Trust ist das Vertrauen des Endpoints und Sensitivity die Stufe der
	// Fälle, die keine eigene tragen (leer = credentials, wie ein Block ohne
	// Einstufung). Der Endpoint ist keine Zeile des Backend-Pools und die Fälle
	// sind keine Blöcke der Datenbank, also nennt beides der Betreiber; die
	// Regel ist die jedes anderen Aufrufs (backends.Trust.Allows): liegt ein
	// Fall darüber, endet der Lauf vor dem ersten Call (ErrAboveTrust).
	Trust       backends.Trust
	Sensitivity backends.Sensitivity
}

// GenStamp ist der Engine-Stempel eines Dump-Records (design/02 §3.3 `gen`).
type GenStamp struct {
	Engine         string `json:"engine,omitempty"`
	EngineVersion  string `json:"engine_version,omitempty"`
	Image          string `json:"image,omitempty"`
	TemplateSHA256 string `json:"template_sha256,omitempty"`
	// Model identifiziert Target (+ Quant/Checkpoint) der Erzeugung — Teil des
	// Stamp-Resume-Gates (KW3): Engine/Image allein trennen zwei Targets nicht.
	Model string `json:"model,omitempty"`
}

// caseLineMaxBytes ist der Zeilendeckel einer Fall-Datei: einzelne Fälle
// (links, rerank) überschreiten das 64-KiB-Default-Token-Limit, 4 MiB deckelt
// stattdessen die Datei, die versehentlich ohne Zeilenumbrüche entstanden ist.
const caseLineMaxBytes = 4 * 1024 * 1024

// LoadCases lädt die Gold-Fälle einer Achse aus <dir>/<axis>.jsonl und
// validiert das axis-Feld jeder Zeile.
func LoadCases(dir, axis string) ([]*Case, error) {
	axis = DataAxis(axis)
	path := filepath.Join(dir, axis+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("goldbench: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	var cases []*Case
	// invalid trennt die Zeilen-Befunde dieses Lesers von den Lesefehlern, die
	// aus jsonl kommen — beide verlassen EachReader als error, tragen aber
	// verschiedene Einkleidungen.
	var invalid error
	collect := func(line int, c Case) error {
		if c.Axis != axis {
			invalid = fmt.Errorf("goldbench: %s:%d: axis %q erwartet, %q gefunden", path, line, axis, c.Axis)
			return invalid
		}
		if c.ID == "" || len(c.Input) == 0 || len(c.Gold) == 0 {
			invalid = fmt.Errorf("goldbench: %s:%d: unvollständiger Fall (id/input/gold)", path, line)
			return invalid
		}
		cases = append(cases, &c)
		return nil
	}
	// Die drei Optionen sind zusammen exakt der bufio.Scanner, der hier vorher
	// stand — er war in allen drei Punkten strenger als die übrigen elf
	// JSONL-Leser des Baums, und das ist Absicht: nur die wirklich leere Zeile
	// wird übersprungen (eine aus Leerzeichen ist ein Fall-Fehler), ein
	// terminales CR gehört nicht zur Zeile, und caseLineMaxBytes deckelt sie.
	err = jsonl.EachReader(f, path, collect,
		jsonl.SkipBlank(false), jsonl.TrimCR(true), jsonl.MaxLine(caseLineMaxBytes))
	switch {
	case err == nil:
		return cases, nil
	case invalid != nil:
		return nil, invalid
	default:
		var le *jsonl.LineError
		if errors.As(err, &le) {
			return nil, fmt.Errorf("goldbench: %w", err)
		}
		return nil, fmt.Errorf("goldbench: scan %s: %w", path, err)
	}
}

// SampleCases begrenzt eine Fall-Liste deterministisch auf n Fälle: Shuffle
// mit festem Seed, dann die ersten n, danach wieder nach ID sortiert. So ist
// die Stichprobe bei gleichem Seed über Läufe und Maschinen hinweg stabil,
// ohne einen Kopf-Bias der Datei zu erben.
func SampleCases(cases []*Case, n int, seed int64) []*Case {
	if n <= 0 || n >= len(cases) {
		return cases
	}
	out := make([]*Case, len(cases))
	copy(out, cases)
	rng := rand.New(rand.NewSource(seed)) //nolint:gosec // deterministisches Sampling, keine Kryptographie
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	out = out[:n]
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// DatasetHash bildet sha256 über die Inhalte aller angeforderten Achsen-
// Dateien in sortierter Dateinamen-Reihenfolge — der Env-Stamp des Reports.
func DatasetHash(dir string, axes []string) (string, error) {
	names := make([]string, len(axes))
	copy(names, axes)
	sort.Strings(names)
	h := sha256.New()
	for _, a := range names {
		b, err := os.ReadFile(filepath.Join(dir, DataAxis(a)+".jsonl"))
		if err != nil {
			return "", fmt.Errorf("goldbench: dataset hash: %w", err)
		}
		_, _ = fmt.Fprintf(h, "%s\n", a)
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
