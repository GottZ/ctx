package goldbench

import (
	"errors"
	"fmt"

	"github.com/GottZ/ctx/internal/backends"
)

// ErrAboveTrust: ein Fall liegt über der Stufe, die der Endpoint nach -trust
// bekommen darf. Der Lauf endet vor dem ersten Call, statt den Fall
// auszulassen: ein Report über eine kleinere Stichprobe sähe aus wie einer
// über die ganze.
var ErrAboveTrust = errors.New("goldbench: -trust lässt die Stufe der Fälle nicht zu")

// admit prüft die Stufen der Fälle, die der Lauf sendet, gegen cfg.Trust.
func admit(cfg Config, jobs []job, axisRuns map[string][]caseRun) error {
	above, first := 0, ""
	var highest backends.Sensitivity
	for _, j := range jobs {
		c := axisRuns[j.axis][j.idx].c
		level := c.Sensitivity
		if level == "" {
			level = cfg.Sensitivity
		}
		if cfg.Trust.Allows(level) {
			continue
		}
		if above == 0 {
			first, highest = c.ID, level
		}
		above++
		highest = backends.MaxSensitivity(highest, level)
	}
	if above == 0 {
		return nil
	}
	return fmt.Errorf("%w: %d von %d Fällen (zuerst %s), bis %s, für einen Endpoint mit -trust %q; Fälle ohne eigenes sensitivity gelten als %s (-sensitivity)",
		ErrAboveTrust, above, len(jobs), first, highest, cfg.Trust, backends.MaxSensitivity(cfg.Sensitivity))
}
