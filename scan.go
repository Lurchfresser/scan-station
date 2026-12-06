package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Ein Auftrag hat keine Gesamtfrist: Ein Stapel in Farbe mit 300 dpi
// braucht leicht mehrere Stunden. Stattdessen gilt:
//   - scanIdle: sendet der Scanner so lange gar nichts, haengt er.
//   - processTimeout: Frist fuer jeden Verarbeitungsschritt (PDF, OCR).
//   - Warten auf Menschen (Umdrehen, Paperless-Frage) hat eigene Fristen.
const (
	scanIdle       = 20 * time.Minute
	processTimeout = 30 * time.Minute
)

type JobState string

const (
	StateIdle    JobState = "idle"
	StateRunning JobState = "running"
	StateDone    JobState = "done"
	StateError   JobState = "error"
)

type ScanOptions struct {
	Mode       string // z.B. "True Gray"
	Resolution int
	Source     string // "Automatic Document Feeder" oder "FlatBed"
	Output     string // outputPDF oder outputPNG
	Duplex     bool   // Einzug doppelseitig: zweiter Durchgang fuer Rueckseiten

	// Names sind die Dateinamen ohne Datum. Ohne Stapelbetrieb zaehlt nur
	// der erste.
	Names []string
	// Batch: mehrere Dokumente in einem Durchgang, getrennt durch je ein
	// leeres Blatt. Mit Duplex trennt ein Blatt, das beidseitig leer ist.
	Batch bool
	// Expected ist die erwartete Zahl Blaetter im Einzug (mit Trennblaettern),
	// 0 = keine Angabe. Weicht die Zahl der Vorderseiten ab, gibt es eine
	// Warnung, denn das Geraet zieht manchmal mehrere Blaetter auf einmal ein.
	Expected  int
	OCR       bool // Texterkennung, Aufrichten und Geradeziehen (nur PDF)
	DropBlank bool // leere Seiten entfernen
}

const (
	outputPDF = "pdf" // alle Seiten in einer PDF-Datei
	outputPNG = "png" // jede Seite als eigene PNG-Datei
)

// outFile ist eine fertige Datei im Arbeitsverzeichnis samt Zielnamen.
type outFile struct {
	path string
	name string
}

type Job struct {
	ID       string    `json:"id"`
	UserID   string    `json:"user_id"`
	UserName string    `json:"user_name"`
	State    JobState  `json:"state"`
	Step     string    `json:"step"`
	Progress int       `json:"progress"`
	Pages    int       `json:"pages"`
	File     string    `json:"file"`
	Files    []string  `json:"files"` // alle erzeugten Dateien, File ist die erste
	Docs     int       `json:"docs"`  // Anzahl Dokumente (Stapelbetrieb)
	Target   string    `json:"target"`
	Note     string    `json:"note"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Waiting  bool      `json:"waiting"` // wartet auf das Umdrehen des Stapels
	Fronts   int       `json:"fronts"`  // Anzahl Vorderseiten beim Doppelseitig-Scan
	// FlipProblem erklaert, warum erneut auf die Rueckseiten gewartet wird
	// (Durchgang gescheitert oder Anzahl passt nicht). Leer beim ersten Mal.
	FlipProblem string `json:"flip_problem"`
	// CanAccept: Es gibt Rueckseiten, deren Anzahl nicht passt; sie
	// koennen trotzdem genommen werden.
	CanAccept bool `json:"can_accept"`
	// CountWarn ist gesetzt, wenn weniger oder mehr Blaetter eingezogen
	// wurden als angegeben. Wird schon beim Umdrehen angezeigt.
	CountWarn string `json:"count_warn"`
	// Confirm: wartet auf die Entscheidung, ob ein auffaelliger Scan
	// trotzdem an Paperless geht.
	Confirm bool `json:"confirm"`

	// Von der Person selbst abgebrochen: dann keine Fehlermeldung schicken.
	canceled bool

	// Arbeitsverzeichnis mit den bisher gescannten Seiten, nur waehrend
	// der Auftrag laeuft. Fuer die Vorschau.
	workdir string
}

// Station fuehrt die Scanauftraege aus. Das Geraet kann nur einen Auftrag
// gleichzeitig bedienen, deshalb laeuft hier immer hoechstens einer.
type Station struct {
	cfg Config

	mu     sync.Mutex
	job    *Job
	busy   bool
	cancel context.CancelFunc

	previewMu sync.Mutex
	flip      chan duplexAction
	confirm   chan bool // Antwort auf "trotzdem an Paperless senden?"

	notify    *Notifier  // nil, wenn Matrix nicht eingerichtet ist
	paperless *Paperless // nil, wenn Paperless nicht eingerichtet ist
}

func NewStation(cfg Config) *Station {
	return &Station{cfg: cfg, notify: NewNotifier(cfg), paperless: NewPaperless(cfg)}
}

// Snapshot gibt eine Kopie des aktuellen oder letzten Auftrags zurueck.
func (s *Station) Snapshot() Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job == nil {
		return Job{State: StateIdle}
	}
	return *s.job
}

func (s *Station) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy
}

var errBusy = errors.New("es laeuft bereits ein Scan")

func (s *Station) Start(u User, opts ScanOptions) error {
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		return errBusy
	}

	ctx, cancel := context.WithCancel(context.Background())
	job := &Job{
		ID:       newToken(8),
		UserID:   u.ID,
		UserName: u.Name,
		State:    StateRunning,
		Step:     "Scanner aufwaermen",
		Target:   u.Target,
		Started:  time.Now(),
	}
	s.job = job
	s.busy = true
	s.cancel = cancel
	s.flip = make(chan duplexAction, 1)
	s.confirm = make(chan bool, 1)
	s.mu.Unlock()

	go func() {
		defer cancel()
		err := s.run(ctx, job, u, opts)

		s.mu.Lock()
		defer s.mu.Unlock()
		job.Finished = time.Now()
		job.Progress = 0
		if err != nil {
			job.State = StateError
			job.Step = ""
			job.Note = err.Error()
			log.Printf("Auftrag %s (%s) fehlgeschlagen: %v", job.ID, u.ID, err)
		} else {
			job.State = StateDone
			job.Step = ""
			log.Printf("Auftrag %s (%s) fertig: %d Seite(n)", job.ID, u.ID, job.Pages)
		}
		s.busy = false
		s.cancel = nil
		s.flip = nil
		s.confirm = nil
		job.Confirm = false
		job.Waiting = false

		if !job.canceled {
			s.notify.Notify(u.ID, resultMessage(job, opts)+s.notify.link())
		}
	}()

	return nil
}

// Cancel bricht einen laufenden Auftrag ab.
func (s *Station) Cancel() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy || s.cancel == nil {
		return false
	}
	s.cancel()
	if s.job != nil {
		s.job.Note = "Abgebrochen."
		s.job.canceled = true
	}
	return true
}

func (s *Station) setStep(job *Job, step string, progress int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job.Step = step
	job.Progress = progress
}

func (s *Station) setPages(job *Job, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job.Pages = n
}

func (s *Station) run(ctx context.Context, job *Job, u User, opts ScanOptions) (err error) {
	workdir, err := os.MkdirTemp("", "scanstation-")
	if err != nil {
		return fmt.Errorf("Arbeitsverzeichnis konnte nicht angelegt werden: %w", err)
	}
	s.mu.Lock()
	job.workdir = workdir
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		job.workdir = ""
		s.mu.Unlock()
		os.RemoveAll(workdir)
	}()

	stamp := job.Started.Format("2006-01-02_1504")
	// Gescannte Seiten gehen nie verloren: Scheitert danach etwas (PDF,
	// Ablage), werden sie als Bilder gesichert. Laeuft vor dem Aufraeumen
	// des Arbeitsverzeichnisses (defer in umgekehrter Reihenfolge).
	var scanned []string
	stored := false
	defer func() {
		if err == nil || stored || ctx.Err() != nil {
			return
		}
		if msg := s.rescuePages(u.ID, scanned, docBases(opts.Names, 1, stamp)[0]); msg != "" {
			err = fmt.Errorf("%v %s", err, msg)
		}
	}()

	label := "Seite"
	if opts.Duplex {
		label = "Vorderseite"
	}
	fronts, err := s.scanPages(ctx, job, workdir, opts, 1, label)
	if err != nil {
		return err
	}
	s.setPages(job, len(fronts))
	scanned = fronts

	var notes []string
	// suspect sammelt Hinweise auf falsch eingezogene Blaetter. Dann geht
	// nichts ungefragt an Paperless.
	var suspect []string
	if warn := countWarning(len(fronts), opts.Expected, opts.Duplex); warn != "" {
		s.mu.Lock()
		job.CountWarn = warn
		s.mu.Unlock()
		notes = append(notes, warn)
		suspect = append(suspect, warn)
	}
	sheets := singleSheets(fronts)
	if opts.Duplex {
		backs, backNotes, err := s.scanBacks(ctx, job, workdir, opts, fronts)
		if err != nil {
			return err
		}
		notes = append(notes, backNotes...)
		if len(backs) > 0 {
			var ok bool
			sheets, ok = pairSheets(fronts, backs)
			if !ok {
				warn := fmt.Sprintf(
					"⚠️ %d Vorderseiten, aber %d Rückseiten. Die Reihenfolge stimmt ab der Abweichung vermutlich nicht.",
					len(fronts), len(backs))
				notes = append(notes, warn)
				suspect = append(suspect, warn)
			}
		}
		scanned = flatten(sheets)
	}

	var docs [][]string
	if opts.Batch {
		s.setStep(job, "Dokumente trennen", 0)
		var seps, dropped int
		docs, seps, dropped = splitSheets(sheets, func(p string) bool {
			blank, _, err := isBlank(p, opts.Resolution, s.cfg.BlankMaxCells)
			return err == nil && blank
		})
		if len(docs) == 0 {
			return errors.New("Es wurden nur leere Seiten gescannt.")
		}
		notes = append(notes, fmt.Sprintf("%d Dokument(e) erkannt, %d Trennblatt/-blätter entfernt.", len(docs), seps))
		if dropped > 0 {
			notes = append(notes, fmt.Sprintf("%d leere Seite(n) entfernt.", dropped))
		}
		if len(opts.Names) > len(docs) {
			notes = append(notes, fmt.Sprintf("Achtung: %d Namen angegeben, aber nur %d Dokument(e) erkannt. "+
				"Fehlt ein Trennblatt oder wurde es nicht als leer erkannt?", len(opts.Names), len(docs)))
		} else if len(opts.Names) < len(docs) {
			notes = append(notes, fmt.Sprintf("Für %d Dokument(e) gab es keinen Namen, sie heißen „scan“.",
				len(docs)-len(opts.Names)))
		}
	} else {
		pages := flatten(sheets)
		if opts.DropBlank {
			s.setStep(job, "Leere Seiten suchen", 0)
			var removed int
			pages, removed = dropBlank(pages, opts.Resolution, s.cfg.BlankMaxCells)
			if removed > 0 {
				notes = append(notes, fmt.Sprintf("%d leere Seite(n) entfernt.", removed))
			}
		}
		docs = [][]string{pages}
	}

	total := 0
	for _, d := range docs {
		total += len(d)
	}
	s.setPages(job, total)
	if len(notes) > 0 {
		s.mu.Lock()
		job.Note = strings.Join(notes, " ")
		s.mu.Unlock()
	}

	bases := docBases(opts.Names, len(docs), stamp)

	var outs []outFile
	for i, doc := range docs {
		base := bases[i]
		if opts.Output == outputPNG {
			// Einzelne Seiten: kein PDF, keine Texterkennung.
			for j, p := range doc {
				outs = append(outs, outFile{path: p, name: fmt.Sprintf("%s_s%03d.png", base, j+1)})
			}
			continue
		}
		name := base + ".pdf"
		pdf := filepath.Join(workdir, name)

		step := "PDF erstellen"
		if len(docs) > 1 {
			step = fmt.Sprintf("PDF %d von %d erstellen", i+1, len(docs))
		}
		s.setStep(job, step, 0)
		if err := s.makePDF(ctx, doc, pdf); err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("Das PDF %s hat länger als %v gebraucht und wurde abgebrochen.", name, processTimeout)
			}
			return err
		}

		// Texterkennung nur fuer die Download-Ablage. Ziele wie Paperless
		// erkennen den Text selbst und drehen dabei auch die Seiten; eine
		// eigene Textebene wuerde das dort verhindern (OCR-Modus "skip").
		if opts.OCR && ocrAvailable() && u.Target == "download" {
			s.setStep(job, strings.Replace(step, "PDF", "Texterkennung", 1), 0)
			if err := s.runOCR(ctx, pdf); err != nil {
				// Ohne Texterkennung ist das PDF weiterhin brauchbar.
				log.Printf("Auftrag %s: OCR uebersprungen fuer %s: %v", job.ID, name, err)
				s.mu.Lock()
				job.Note = strings.TrimSpace(job.Note + " Die Texterkennung für " + name + " ist fehlgeschlagen, das PDF enthält nur Bilder.")
				s.mu.Unlock()
			}
		}
		outs = append(outs, outFile{path: pdf, name: name})
	}

	// Immer zuerst lokal ablegen. Bei Paperless ist das die Sicherungskopie,
	// falls Paperless den Scan ablehnt oder nicht erreichbar ist; sie wird
	// mit der Aufbewahrungsfrist geloescht.
	s.setStep(job, "Ablegen", 0)
	if err := s.storeAll(outs, u.ID); err != nil {
		return err
	}
	stored = true
	s.mu.Lock()
	job.File = outs[0].name
	job.Files = nil
	for _, o := range outs {
		job.Files = append(job.Files, o.name)
	}
	job.Docs = len(docs)
	s.mu.Unlock()

	if u.Target == "paperless" {
		if s.paperless == nil {
			return errors.New("Paperless ist nicht eingerichtet. Der Scan liegt hier zum Download bereit.")
		}
		if len(suspect) > 0 {
			send, err := s.askUpload(ctx, job, suspect)
			if err != nil {
				return err
			}
			if !send {
				s.mu.Lock()
				job.Note = strings.TrimSpace(job.Note + " Nicht an Paperless gesendet, der Scan liegt hier zum Download bereit.")
				s.mu.Unlock()
				return nil
			}
		}
		s.setStep(job, "An Paperless senden", 0)
		tags, err := s.paperless.TagIDs(ctx)
		if err != nil {
			// Ohne Tag ankommen ist besser als gar nicht.
			log.Printf("Paperless: %v", err)
			s.mu.Lock()
			job.Note = strings.TrimSpace(job.Note + " Der Tag für die Texterkennung konnte nicht gesetzt werden (" + err.Error() + ").")
			s.mu.Unlock()
		}
		var tasks []paperlessTask
		for _, o := range outs {
			task, err := s.paperless.Upload(ctx, o.path, o.name, tags)
			if err != nil {
				return fmt.Errorf("%v Der Scan liegt hier zum Download bereit.", err)
			}
			tasks = append(tasks, paperlessTask{id: task, name: o.name})
		}
		s.mu.Lock()
		job.Note = strings.TrimSpace(job.Note + " An Paperless übergeben, die Verarbeitung dort dauert einen Moment.")
		s.mu.Unlock()
		go s.followPaperless(u.ID, tasks)
	}

	return nil
}

// docBases vergibt die Dateinamen (ohne Endung) fuer n Dokumente in der
// Reihenfolge der Namen. Ohne Namen heisst ein Dokument "scan". Kommt ein
// Name mehrfach vor, bekommen die weiteren _2, _3, ..., damit sich die
// Dateien nicht ueberschreiben.
func docBases(names []string, n int, stamp string) []string {
	used := map[string]int{}
	out := make([]string, n)
	for i := range out {
		name := "scan"
		if i < len(names) && names[i] != "" {
			name = names[i]
		}
		base := name + "_" + stamp
		used[base]++
		if k := used[base]; k > 1 {
			base = fmt.Sprintf("%s_%d", base, k)
		}
		out[i] = base
	}
	return out
}

// rescuePages legt gescannte Seiten als einzelne Bilder in der Ablage ab,
// wenn der Auftrag danach gescheitert ist. Gibt einen Satz fuer die
// Fehlermeldung zurueck, oder "", wenn es nichts zu sichern gab.
func (s *Station) rescuePages(userID string, pages []string, base string) string {
	var outs []outFile
	for _, p := range pages {
		if st, err := os.Stat(p); err != nil || st.Size() == 0 {
			continue
		}
		outs = append(outs, outFile{path: p, name: fmt.Sprintf("%s_seiten_s%03d.png", base, len(outs)+1)})
	}
	if len(outs) == 0 {
		return ""
	}
	if err := s.storeAll(outs, userID); err != nil {
		log.Printf("Seiten konnten nicht gesichert werden: %v", err)
		return ""
	}
	log.Printf("%d Seite(n) nach Fehler gesichert als %s_seiten_s*.png", len(outs), base)
	return fmt.Sprintf("Die %d gescannten Seiten sind nicht verloren, sie liegen als Bilder zum Download bereit (%s bis %s).",
		len(outs), outs[0].name, outs[len(outs)-1].name)
}

func (s *Station) storeAll(outs []outFile, userID string) error {
	for _, o := range outs {
		if err := s.store(o.path, userID, o.name); err != nil {
			return err
		}
	}
	return nil
}

// scanBacks wartet, bis der Stapel umgedreht ist, und scannt die
// Rueckseiten (in Scanreihenfolge, also umgekehrt). Scheitert der Durchgang
// oder passt die Anzahl nicht, wird gefragt, ob er wiederholt werden soll;
// die Vorderseiten bleiben dabei erhalten. Ohne Rueckseiten (uebersprungen,
// keine Antwort) kommt nil zurueck.
func (s *Station) scanBacks(ctx context.Context, job *Job, workdir string, opts ScanOptions, fronts []string) ([]string, []string, error) {
	s.mu.Lock()
	warn := job.CountWarn
	s.mu.Unlock()

	msg := fmt.Sprintf(
		"🔄 Vorderseiten fertig (%d). Stapel aus der Ablage nehmen, als Ganzes umdrehen "+
			"und wieder einlegen. Dann hier „weiter“ antworten (oder „fertig“ ohne Rückseiten).",
		len(fronts))
	if warn != "" {
		msg += "\n" + warn + " Wenn du neu scannen willst, brich den Auftrag ab."
	}
	problem := ""
	var backs []string // letzter Durchgang mit falscher Anzahl, sonst nil

	for {
		s.mu.Lock()
		job.Waiting = true
		job.Fronts = len(fronts)
		job.FlipProblem = problem
		job.CanAccept = backs != nil
		job.Step = "Stapel umdrehen und erneut einlegen"
		if problem != "" {
			job.Step = "Rückseiten erneut einlegen"
		}
		job.Progress = 0
		flip := s.flip
		s.mu.Unlock()
		s.notify.Notify(job.UserID, msg+s.notify.link())

		var act duplexAction
		select {
		case act = <-flip:
		case <-ctx.Done():
			return nil, nil, errors.New("Der Scan wurde abgebrochen.")
		case <-time.After(duplexWait):
			s.mu.Lock()
			job.Waiting = false
			s.mu.Unlock()
			if backs != nil {
				return backs, []string{"Keine Antwort, die Rückseiten wurden trotz falscher Anzahl genommen."}, nil
			}
			return nil, []string{"Es wurde nicht umgedreht, nur die Vorderseiten wurden gespeichert."}, nil
		}
		s.mu.Lock()
		job.FlipProblem = ""
		job.CanAccept = false
		s.mu.Unlock()

		switch act {
		case duplexSkip:
			return nil, nil, nil
		case duplexAccept:
			if backs != nil {
				return backs, nil, nil
			}
		}

		// Neuer Durchgang: Reste eines vorigen Versuchs entfernen, sonst
		// mischen sie sich unter die neuen Seiten.
		removePages(backs)
		backs = nil
		got, err := s.scanPages(ctx, job, workdir, opts, len(fronts)+1, "Rückseite")
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, err
			}
			problem = "Die Rückseiten konnten nicht gescannt werden: " + err.Error()
			msg = "⚠️ " + problem + "\nDie Vorderseiten sind gesichert. Stapel wieder umgedreht einlegen und " +
				"„nochmal“ antworten, oder „fertig“ für nur die Vorderseiten."
			continue
		}
		if len(got) == len(fronts) {
			return got, nil, nil
		}
		backs = got
		problem = fmt.Sprintf("%d Vorderseiten, aber %d Rückseiten gescannt. "+
			"Vermutlich wurden Blätter doppelt oder gar nicht eingezogen.", len(fronts), len(got))
		msg = "⚠️ " + problem + "\nStapel wieder umgedreht einlegen und „nochmal“ antworten, " +
			"„behalten“, um diese Rückseiten trotzdem zu nehmen, oder „fertig“ für nur die Vorderseiten."
	}
}

func removePages(pages []string) {
	for _, p := range pages {
		os.Remove(p)
	}
}

// Ohne Antwort geht ein auffaelliger Scan nach dieser Zeit nicht an
// Paperless, damit das Geraet nicht ewig blockiert ist.
const confirmWait = 30 * time.Minute

// askUpload fragt, ob ein auffaelliger Scan trotzdem an Paperless gehen
// soll. Die Dateien liegen da schon in der Download-Ablage zum Pruefen.
func (s *Station) askUpload(ctx context.Context, job *Job, reasons []string) (bool, error) {
	s.mu.Lock()
	job.Confirm = true
	job.Step = "Warte auf Entscheidung: trotzdem an Paperless senden?"
	job.Progress = 0
	ch := s.confirm
	files := append([]string(nil), job.Files...)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		job.Confirm = false
		s.mu.Unlock()
	}()

	s.notify.Notify(job.UserID, strings.Join(reasons, "\n")+
		"\n❓ Soll der Scan trotzdem an Paperless? Antworte „senden“ oder „behalten“ "+
		"(dann bleibt er nur hier zum Download). Ohne Antwort wird er nach 30 Minuten nicht gesendet."+
		previewLinks(s.notify.fileLinks(files))+s.notify.link())

	select {
	case send := <-ch:
		return send, nil
	case <-ctx.Done():
		return false, errors.New("Der Scan wurde abgebrochen. Er liegt hier zum Download bereit.")
	case <-time.After(confirmWait):
		return false, nil
	}
}

func previewLinks(links string) string {
	if links == "" {
		return ""
	}
	return "\n\nZum Prüfen ansehen:" + links
}

// ConfirmUpload beantwortet die Frage aus askUpload. Nur die Person, der
// der Auftrag gehoert, darf das.
func (s *Station) ConfirmUpload(userID string, send bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy || s.job == nil || s.job.UserID != userID || !s.job.Confirm || s.confirm == nil {
		return false
	}
	select {
	case s.confirm <- send:
		s.job.Confirm = false
		return true
	default:
		return false
	}
}

// countWarning meldet, wenn die Zahl der eingezogenen Blaetter nicht der
// angegebenen entspricht. Beim Doppelseitig-Scan zaehlen die Vorderseiten.
func countWarning(got, want int, duplex bool) string {
	if want <= 0 || got == want {
		return ""
	}
	what := "Seiten"
	if duplex {
		what = "Vorderseiten"
	}
	if got < want {
		return fmt.Sprintf("⚠️ %d Blätter angegeben, aber nur %d %s gescannt. "+
			"Vermutlich wurden mehrere Blätter auf einmal eingezogen, dann fehlen Seiten "+
			"und die Trennung in Dokumente stimmt eventuell nicht.", want, got, what)
	}
	return fmt.Sprintf("⚠️ %d Blätter angegeben, aber %d %s gescannt. "+
		"Lag ein Blatt zu viel im Einzug?", want, got, what)
}

// resultMessage formuliert die Nachricht zum Ende eines Auftrags.
func resultMessage(job *Job, opts ScanOptions) string {
	if job.State == StateError {
		return "❌ Scan fehlgeschlagen: " + job.Note
	}
	what := fmt.Sprintf("%d Seite(n)", job.Pages)
	if opts.Output == outputPNG {
		what = fmt.Sprintf("%d Bild(er)", job.Pages)
	}
	file := job.File
	if opts.Output == outputPNG && job.Pages > 1 {
		// ..._s001.png bis ..._s004.png
		file = fmt.Sprintf("%s bis %s", job.File,
			strings.Replace(job.File, "_s001.png", fmt.Sprintf("_s%03d.png", job.Pages), 1))
	}
	if job.Docs > 1 {
		what = fmt.Sprintf("%d Dokumente, %d Seite(n)", job.Docs, job.Pages)
		file = strings.Join(job.Files, ", ")
		if opts.Output == outputPNG {
			file = fmt.Sprintf("%d Bilder", len(job.Files))
		}
	}
	msg := fmt.Sprintf("✅ Scan fertig: %s, %s", what, file)
	if job.Note != "" {
		msg += "\n" + job.Note
	}
	return msg
}

func ocrAvailable() bool {
	_, err := exec.LookPath("ocrmypdf")
	return err == nil
}

var progressRe = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)%`)

// scanPages scannt einen Durchgang. Die Seiten werden ab Nummer start
// abgelegt (page_<start>.png, ...), zurueck kommen nur die dieses Durchgangs.
// label beschriftet den Fortschritt ("Seite", "Vorderseite", "Rueckseite").
func (s *Station) scanPages(ctx context.Context, job *Job, workdir string, opts ScanOptions, start int, label string) ([]string, error) {
	args := []string{
		"-d", s.cfg.Scanner,
		"--source", opts.Source,
		"--mode", opts.Mode,
		"--resolution", fmt.Sprint(opts.Resolution),
		"-l", "0", "-t", "0",
		"-x", fmt.Sprint(s.cfg.PaperWidthMM),
		"-y", fmt.Sprint(s.cfg.PaperHeightMM),
		"--format=png",
		"--progress",
	}
	if opts.Source == sourceFlatbed {
		args = append(args, "-o", filepath.Join(workdir, fmt.Sprintf("page_%03d.png", start)))
	} else {
		args = append(args, "--batch="+filepath.Join(workdir, "page_%03d.png"),
			fmt.Sprintf("--batch-start=%d", start), "--batch-print")
	}

	// Haengt der Scanner (sendet scanIdle lang nichts), wird scanimage
	// beendet. Jede Zeile von scanimage (Fortschritt) setzt die Frist zurueck.
	scanCtx, stopScan := context.WithCancel(ctx)
	defer stopScan()
	var stalled atomic.Bool
	watchdog := time.AfterFunc(scanIdle, func() {
		stalled.Store(true)
		stopScan()
	})
	defer watchdog.Stop()

	cmd := exec.CommandContext(scanCtx, "scanimage", args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("scanimage konnte nicht gestartet werden: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		io.Copy(io.Discard, stdout)
	}()

	// scanimage schreibt Fortschritt und Fehler nach stderr. Die letzten
	// Zeilen werden aufbewahrt, um im Fehlerfall etwas sagen zu koennen.
	var tail []string
	sc := bufio.NewScanner(stderr)
	sc.Split(scanLinesAndCR)
	pagesSeen := 0
	for sc.Scan() {
		watchdog.Reset(scanIdle)
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if m := progressRe.FindStringSubmatch(line); m != nil {
			var p float64
			fmt.Sscanf(m[1], "%f", &p)
			// "Scanning page N" kommt zu Beginn der Seite, pagesSeen ist also
			// schon die aktuelle Seite. Beim Flachbett fehlt die Zeile.
			s.setStep(job, fmt.Sprintf("%s %d scannen", label, max(pagesSeen, 1)), int(p))
			continue
		}
		if strings.Contains(line, "Scanning page") {
			pagesSeen++
			s.setStep(job, fmt.Sprintf("%s %d scannen", label, pagesSeen), 0)
			s.setPages(job, start-1+pagesSeen)
			continue
		}
		tail = append(tail, line)
		if len(tail) > 12 {
			tail = tail[1:]
		}
	}
	waitErr := cmd.Wait()
	wg.Wait()

	pages, globErr := filepath.Glob(filepath.Join(workdir, "page_*.png"))
	if globErr != nil {
		return nil, globErr
	}
	// Teilweise geschriebene Dateien am Ende eines Stapels verwerfen.
	var good []string
	for _, p := range pages {
		var n int
		if _, err := fmt.Sscanf(filepath.Base(p), "page_%d.png", &n); err != nil || n < start {
			continue // anderer Durchgang
		}
		if st, err := os.Stat(p); err == nil && st.Size() > 0 {
			good = append(good, p)
		} else {
			os.Remove(p)
		}
	}
	sort.Strings(good)

	if len(good) > 0 {
		// Beim Stapelscan endet scanimage regulaer mit einem Fehler, sobald
		// der Einzug leer ist. Solange Seiten entstanden sind, ist das in
		// Ordnung.
		return good, nil
	}

	if ctx.Err() != nil {
		return nil, errors.New("Der Scan wurde abgebrochen.")
	}
	if stalled.Load() {
		return nil, fmt.Errorf("Der Scanner hat %v lang nichts gesendet und wurde gestoppt. Ist ein Blatt hängen geblieben?", scanIdle)
	}
	return nil, fmt.Errorf("Es wurde keine Seite gescannt. %s", explainScanError(strings.Join(tail, " "), waitErr))
}

// explainScanError macht aus den Meldungen von scanimage einen Satz, mit dem
// man am Geraet etwas anfangen kann.
func explainScanError(out string, waitErr error) string {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "cover is open"), strings.Contains(low, "cover open"):
		return "Die Klappe am Gerät ist offen. Bitte schließen und erneut versuchen."
	case strings.Contains(low, "out of documents"), strings.Contains(low, "no documents"):
		return "Der Vorlageneinzug ist leer. Legen Sie die Blätter ein, oder wählen Sie das Flachbett."
	case strings.Contains(low, "document feeder jammed"), strings.Contains(low, "jam"):
		return "Papierstau im Einzug. Bitte das Blatt entfernen."
	case strings.Contains(low, "device busy"), strings.Contains(low, "busy"):
		return "Das Gerät ist beschäftigt. Warten Sie einen Moment und versuchen Sie es erneut."
	case strings.Contains(low, "invalid argument"):
		// Kommt auch, wenn der Treiber das Gerät gar nicht erreicht oder das
		// SANE-Backend nicht geladen wurde, nicht nur bei falschen Optionen.
		return "Das Gerät hat die Einstellungen abgelehnt oder ist nicht erreichbar. " +
			"Prüfen Sie, ob der Scanner eingeschaltet ist, und versuchen Sie sonst eine niedrigere Auflösung."
	case strings.Contains(low, "error during device i/o"), strings.Contains(low, "network"):
		return "Keine Verbindung zum Scanner. Prüfen Sie, ob das Gerät eingeschaltet und im Netz ist."
	case out != "":
		return "Meldung des Scanners: " + firstLine(out)
	case waitErr != nil:
		return "scanimage endete mit: " + waitErr.Error()
	}
	return "Keine weitere Meldung vorhanden."
}

func (s *Station) makePDF(ctx context.Context, pages []string, out string) error {
	ctx, cancel := context.WithTimeout(ctx, processTimeout)
	defer cancel()
	args := append([]string{}, pages...)
	args = append(args, "-o", out)
	cmd := exec.CommandContext(ctx, "img2pdf", args...)
	if msg, err := runCaptured(cmd); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("PDF konnte nicht erstellt werden: %s", msgOr(msg, err))
	}
	return nil
}

func (s *Station) runOCR(ctx context.Context, pdf string) error {
	ctx, cancel := context.WithTimeout(ctx, processTimeout)
	defer cancel()
	tmp := pdf + ".ocr"
	cmd := exec.CommandContext(ctx, "ocrmypdf",
		"-l", s.cfg.OCRLang, "--optimize", "1",
		// Verkehrt herum oder quer eingelegte Seiten aufrichten (Tesseract
		// erkennt die Ausrichtung). Sonst wuerde der Text auf dem Kopf
		// gelesen, und Paperless dreht Seiten mit Textebene nicht mehr.
		// Die Erkennung ist bei diesen Scans recht unsicher (Konfidenz oft
		// 3-12), die Standardschwelle 14 dreht fast nichts. Getestet: Seiten,
		// die schon richtig stehen, werden zuverlaessig als aufrecht erkannt
		// und nicht gedreht, deshalb ist eine niedrige Schwelle unbedenklich.
		"--rotate-pages", "--rotate-pages-threshold", "2",
		// Schraeg eingezogene Blaetter gerade ziehen (gemessen 0,5 bis 2,5
		// Grad, je Blatt verschieden).
		"--deskew",
		"--quiet", pdf, tmp)
	if msg, err := runCaptured(cmd); err != nil {
		os.Remove(tmp)
		return errors.New(msgOr(msg, err))
	}
	return os.Rename(tmp, pdf)
}

type paperlessTask struct {
	id   string
	name string
}

// followPaperless verfolgt im Hintergrund, ob Paperless die Dokumente
// angenommen hat, und meldet das Ergebnis per Matrix.
func (s *Station) followPaperless(userID string, tasks []paperlessTask) {
	for _, t := range tasks {
		ctx, cancel := context.WithTimeout(context.Background(), paperlessFollow)
		res, err := s.paperless.Follow(ctx, t.id)
		cancel()
		switch {
		case err != nil:
			log.Printf("Paperless: Ergebnis fuer %s unbekannt: %v", t.name, err)
		case res.OK:
			log.Printf("Paperless: %s angenommen %s", t.name, res.DocURL)
			msg := "📄 In Paperless angekommen: " + t.name
			if res.DocURL != "" {
				msg += "\n" + res.DocURL
			}
			s.notify.Notify(userID, msg)
		default:
			log.Printf("Paperless: %s abgelehnt: %s", t.name, res.Message)
			s.notify.Notify(userID, fmt.Sprintf(
				"⚠️ Paperless hat %s nicht übernommen: %s\nDie Datei liegt noch zum Download bereit.",
				t.name, res.Message)+s.notify.link())
		}
	}
}

// store legt eine Datei im Ordner der Person ab, sichtbar nur fuer sie.
func (s *Station) store(src, userID, name string) error {
	dir := filepath.Join(s.cfg.DataDir, userID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("Zielordner konnte nicht angelegt werden: %w", err)
	}
	dst := filepath.Join(dir, name)

	// Kopieren statt Umbenennen, da /tmp auf einem anderen Dateisystem
	// liegen kann.
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dst + ".part"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

type StoredFile struct {
	Name    string
	Size    int64
	ModTime time.Time
}

func (s *Station) listFiles(userID string) ([]StoredFile, error) {
	dir := filepath.Join(s.cfg.DataDir, userID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var files []StoredFile
	for _, e := range entries {
		if e.IsDir() || !validFileName.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, StoredFile{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool {
		// Seiten eines Auftrags haben fast dieselbe Zeit, deshalb pro
		// Minute nach Namen sortieren, damit s001, s002, ... in Reihe stehen.
		ti, tj := files[i].ModTime.Truncate(time.Minute), files[j].ModTime.Truncate(time.Minute)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return files[i].Name < files[j].Name
	})
	return files, nil
}

func (s *Station) filePath(userID, name string) (string, error) {
	if !validFileName.MatchString(name) {
		return "", errors.New("ungueltiger Dateiname")
	}
	return filepath.Join(s.cfg.DataDir, userID, name), nil
}

func (s *Station) deleteFile(userID, name string) error {
	p, err := s.filePath(userID, name)
	if err != nil {
		return err
	}
	return os.Remove(p)
}

// cleanup loescht Dateien, die aelter sind als die konfigurierte Aufbewahrung.
func (s *Station) cleanup() {
	if s.cfg.RetentionDays <= 0 {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -s.cfg.RetentionDays)

	for _, u := range s.cfg.Users {
		files, err := s.listFiles(u.ID)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.ModTime.Before(cutoff) {
				if err := s.deleteFile(u.ID, f.Name); err == nil {
					log.Printf("Aufbewahrungsfrist abgelaufen, geloescht: %s/%s", u.ID, f.Name)
				}
			}
		}
	}
}

func (s *Station) startCleanupLoop() {
	go func() {
		for {
			s.cleanup()
			time.Sleep(6 * time.Hour)
		}
	}()
}
