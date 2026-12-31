package config

import (
	"os"
	"reflect"
	"strings"
)

// The settings on the cosine scale of the serving embedding model (migration
// 202).
//
// A key tagged scale:"cosine" holds a cosine (or a cosine distance) of one
// embedding model's space — query.semantic_floor, recall_check.epsilon. The
// same number means something else under another model, so a value counts
// only for the model it was set under: a settings row carries that model as a
// stamp in its metadata (written with the row while a model serves; bound by
// the first switch or migration 202 otherwise), and the override layer drops
// a row stamped with another model than the serving one
// (settings.bindCosineRows). An environment value carries no model: a confirm
// refuses while one is set (events.confirmPreflightBinding).

// ScaleCosine is the scale tag of a cosine-scale key.
const ScaleCosine = "cosine"

// CosineScaleKeys returns the cosine-scale keys, in registry order.
func CosineScaleKeys() []string {
	var out []string
	for _, e := range registry() {
		if e.Scale == ScaleCosine {
			out = append(out, e.Key)
		}
	}
	return out
}

// IsCosineScale reports whether key is a cosine-scale key.
func IsCosineScale(key string) bool {
	e, ok := entryByKey()[key]
	return ok && e.Scale == ScaleCosine
}

// EnvSets reports whether the environment has a value for key, for whoever has to
// know before the configuration is read. An empty one is none, as everywhere.
func EnvSets(key string) bool {
	e, ok := entryByKey()[key]
	return ok && e.EnvVar != "-" && strings.TrimSpace(os.Getenv(e.EnvVar)) != ""
}

// CosineEnvOverrides returns, in registry order, the environment variables
// that set a cosine-scale key to a value other than its default: such a
// value is bound to no model and would apply to whichever serves. A value the
// key's parser refuses counts as set (it is not the default either).
func CosineEnvOverrides() []string {
	var out []string
	for _, e := range registry() {
		if e.Scale != ScaleCosine || e.EnvVar == "-" {
			continue
		}
		raw, ok := os.LookupEnv(e.EnvVar)
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		v, err := parserFor(e.typ)(raw, nil)
		if err == nil && reflect.DeepEqual(v, e.defVal) {
			continue
		}
		out = append(out, e.EnvVar)
	}
	return out
}
