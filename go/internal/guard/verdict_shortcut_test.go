package guard

import (
	"strings"
	"testing"
)

// TestVerdictShortcut pins what the shortcut proves and, row by row, the
// counter-examples of the review of #635 (H1/H2, round 2 B1): a sign, a
// comparison, a currency, a status emoji, a CJK sign, a dated title of a
// series, a value that is the prefix of another, a word inside a longer one,
// a claim quoted as refuted — each of them N says and C does not, and none
// may be taken without the model. Only an equal pair is.
func TestVerdictShortcut(t *testing.T) {
	blk := func(title, content string) *VerdictBlock {
		return &VerdictBlock{Title: title, Content: content, TypeName: "knowledge", Category: "learnings"}
	}
	long := "Der Guard prüft jeden neuen Block gegen seine nächsten Nachbarn und archiviert nur, was nachweislich nichts hinzufügt; alles andere bleibt sichtbar."
	base := "Stand der Server im Rechenzentrum Nord nach der Wartung am Dienstag: "
	lim := "Nach der Messreihe vom Dienstag setzen wir für alle Mandanten im Importdienst den neuen Grenzwert für gleichzeitige Verbindungen je Knoten verbindlich fest, er beträgt ab sofort 10"
	cold := "im Kühlhaus drei am Morgen, die Abweichung zum Sollwert ist hoch, Alarm wurde ausgelöst und die Ware ist gesperrt bis zur Prüfung durch das Labor."
	maint := "des Clusters am Freitag um 22 Uhr, Dauer zwei Stunden, betroffen sind alle Mandanten im Rechenzentrum Nord, Rückfragen bitte an das Team Betrieb."
	backup := "Backup-Lauf erfolgreich, 0 Fehler, 1532 Dateien gesichert, Dauer 14 Minuten, Ziel NAS zwei, Prüfsummen stimmen, keine Warnungen im Protokoll, nächster Lauf planmäßig."
	leak := "Der Speicherleck im Importdienst tritt nur bei Dateien über zwei Gigabyte auf und ist durch den Patch vom Montag behoben worden, die Messreihe bestätigt das."
	for _, tc := range []struct {
		name string
		n, c *VerdictBlock
		want string
	}{
		{"equal after folding whitespace", blk("T", "  Ä b\n\nC "), blk("T", "Ä b C"), VerdictSame},
		{"case is kept", blk("T", "ä b c"), blk("T", "Ä b c"), ""},
		{"equal, titles differ in whitespace only", blk("Guard  kurz", long), blk("Guard kurz", long+"\n"), VerdictSame},
		{"equal, another category", &VerdictBlock{Title: "T", Content: long, TypeName: "knowledge", Category: "decisions"}, blk("T", long), ""},
		{"equal content, dated titles of a series", blk("Backup 2026-12-15", long), blk("Backup 2026-12-14", long), ""},
		{"contained, same title", blk("Guard", long), blk("Guard", "Vorwort. "+long+" Nachwort mit mehr."), ""},
		{"contained, title in C's content", blk("Nachwort", long), blk("Guard", long+" Nachwort mit mehr."), ""},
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
		// Round 2 (B1): each was "contained" before; the first ran the whole
		// path to an archive without a model call.
		{"value 10 inside 100", blk("Grenzwert Import", lim), blk("Grenzwert Import", lim+"0 und gilt bis auf Weiteres."), ""},
		{"value 10 inside 100, title inside C's title", blk("Grenzwert Import", lim), blk("Grenzwert Import alt", lim+"0 und gilt bis auf Weiteres."), ""},
		{"18 inside -18", blk("Kühlhaus", "18 Grad "+cold), blk("Kühlhaus drei", "-18 Grad "+cold+" Nachtrag folgt."), ""},
		{"planned inside unplanned", blk("Wartung", "geplante Abschaltung "+maint), blk("Wartung Cluster", "Ungeplante Abschaltung und danach: ungeplante Abschaltung "+maint+" Ende."), ""},
		{"series title 1 inside 12, same content", blk("Backup-Lauf 1", backup), blk("Backup-Lauf 12", backup), ""},
		{"series title v5.9 inside v5.98, same content", blk("Deploy v5.9", backup), blk("Deploy v5.98", backup), ""},
		{"claim quoted as refuted", blk("Speicherleck Importdienst", leak), blk("Speicherleck Importdienst widerlegt", "Frühere Annahme, inzwischen widerlegt: "+leak+" Gilt nicht mehr, Ursache offen."), ""},
	} {
		if got := VerdictShortcut(tc.n, tc.c); got != tc.want {
			t.Errorf("%s: VerdictShortcut = %q, want %q", tc.name, got, tc.want)
		}
	}
}
