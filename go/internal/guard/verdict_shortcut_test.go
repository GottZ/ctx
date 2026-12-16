package guard

import (
	"strings"
	"testing"
)

// TestVerdictShortcut pins what the shortcut proves and, row by row, the
// counter-examples of the review of #635 (H1/H2): a sign, a comparison, a
// currency, a status emoji, a CJK sign, a dated title of a series — each of
// them N says and C does not, and none may be taken without the model.
func TestVerdictShortcut(t *testing.T) {
	blk := func(title, content string) *VerdictBlock {
		return &VerdictBlock{Title: title, Content: content, TypeName: "knowledge", Category: "learnings"}
	}
	long := "Der Guard prüft jeden neuen Block gegen seine nächsten Nachbarn und archiviert nur, was nachweislich nichts hinzufügt; alles andere bleibt sichtbar."
	base := "Stand der Server im Rechenzentrum Nord nach der Wartung am Dienstag: "
	for _, tc := range []struct {
		name string
		n, c *VerdictBlock
		want string
	}{
		{"equal after folding whitespace", blk("T", "  Ä b\n\nC "), blk("T", "Ä b C"), VerdictSame},
		{"case is kept", blk("T", "ä b c"), blk("T", "Ä b c"), ""},
		{"equal content, dated titles of a series", blk("Backup 2026-12-15", long), blk("Backup 2026-12-14", long), ""},
		{"contained, same title", blk("Guard", long), blk("Guard", "Vorwort. "+long+" Nachwort mit mehr."), VerdictContained},
		{"contained, title in C's content", blk("Nachwort", long), blk("Guard", long+" Nachwort mit mehr."), VerdictContained},
		{"contained, title of its own", blk("Guard am 16.12.", long), blk("Guard", long+" mehr"), ""},
		{"too short", blk("T", "kurzer Block mit wenigen Wörtern"), blk("T", "ein kurzer Block mit wenigen Wörtern und mehr"), ""},
		{"another type", &VerdictBlock{Title: "T", Content: long, TypeName: "reference", Category: "learnings"}, blk("T", long), ""},
		{"emoji status", blk("S", base+"| web01 | ❌ | web02 | ❌ | db01 | ❌ | Rückmeldung an das Team per Mail, Ticket bleibt offen bis Freitag."),
			blk("S", base+"| web01 | ✅ | web02 | ✅ | db01 | ✅ | Rückmeldung an das Team per Mail, Ticket bleibt offen bis Freitag. Zusätzlich: Monitoring ergänzt."), ""},
		{"sign", blk("K", "Messung im Kühlhaus drei am Morgen ergab eine Temperatur von -18 Grad, die Abweichung zum Sollwert beträgt -2 Grad, Alarm wurde nicht ausgelöst und die Ware bleibt freigegeben."),
			blk("K", "Messung im Kühlhaus drei am Morgen ergab eine Temperatur von 18 Grad, die Abweichung zum Sollwert beträgt 2 Grad, Alarm wurde nicht ausgelöst und die Ware bleibt freigegeben. Nachtrag folgt."), ""},
		{"comparison", blk("P", "Die Prüfung im Abrechnungsdienst lautet if saldo < limit then sperre konto else gib frei, das gilt für alle Mandanten ab Version sieben und wurde im Review so abgenommen."),
			blk("P", "Die Prüfung im Abrechnungsdienst lautet if saldo > limit then sperre konto else gib frei, das gilt für alle Mandanten ab Version sieben und wurde im Review so abgenommen."), ""},
		{"currency", blk("A", "Das Angebot des Lieferanten für die neuen Server beträgt 12000 € netto pro Jahr inklusive Wartung, Laufzeit drei Jahre, Kündigung jeweils zum Quartalsende möglich laut Vertrag."),
			blk("A", "Das Angebot des Lieferanten für die neuen Server beträgt 12000 $ netto pro Jahr inklusive Wartung, Laufzeit drei Jahre, Kündigung jeweils zum Quartalsende möglich laut Vertrag."), ""},
		{"cjk sign", blk("C", "测试结果：温度为 -5 度，湿度为 40%，设备运行正常，没有告警，下次检查在周五，负责人是王工，记录已归档，备注无，状态良好，结论通过，请知悉，谢谢配合，完毕，确认，签字，存档，结束，附件无"),
			blk("C", "测试结果：温度为 5 度，湿度为 40%，设备运行正常，没有告警，下次检查在周五，负责人是王工，记录已归档，备注无，状态良好，结论通过，请知悉，谢谢配合，完毕，确认，签字，存档，结束，附件无"), ""},
		{"one word changed", blk("G", strings.Replace(long, "nichts", "etwas", 1)), blk("G", long+" mehr"), ""},
		{"empty", blk("T", ""), blk("T", "x"), ""},
	} {
		if got := VerdictShortcut(tc.n, tc.c); got != tc.want {
			t.Errorf("%s: VerdictShortcut = %q, want %q", tc.name, got, tc.want)
		}
	}
}
