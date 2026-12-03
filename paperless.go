package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Paperless spricht mit der REST-API von Paperless-ngx. Hochgeladene
// Dokumente landen in der Warteschlange von Paperless; dort werden sie
// erkannt (OCR), gedreht, gerade gezogen und abgelegt.
type Paperless struct {
	url    string
	token  string
	tag    string // Name des Tags fuer neue Dokumente, leer: keiner
	client *http.Client

	mu    sync.Mutex
	tagID int // gemerkte ID von tag, 0: noch nicht nachgesehen
}

// So lange wird verfolgt, ob Paperless ein Dokument angenommen hat.
const paperlessFollow = 20 * time.Minute

func NewPaperless(cfg Config) *Paperless {
	if cfg.PaperlessURL == "" || cfg.PaperlessToken == "" {
		return nil
	}
	return &Paperless{
		url:   strings.TrimRight(cfg.PaperlessURL, "/"),
		token: cfg.PaperlessToken,
		tag:   cfg.PaperlessTag,
		// Grosszuegig: ein Stapel in Farbe kann einige 10 MB haben.
		client: &http.Client{Timeout: 5 * time.Minute},
	}
}

// CheckLogin prueft beim Start Adresse und Token.
func (p *Paperless) CheckLogin() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out struct {
		Count int `json:"count"`
	}
	if err := p.getJSON(ctx, "/api/documents/?page_size=1&fields=id", &out); err != nil {
		log.Printf("WARNUNG: Paperless unter %s nicht nutzbar, Scans bleiben nur zum Download: %v", p.url, err)
		return
	}
	log.Printf("Paperless: verbunden mit %s (%d Dokumente)", p.url, out.Count)
}

// TagIDs liefert die IDs der Tags, die neue Dokumente bekommen sollen. Den
// konfigurierten Tag legt sie an, falls es ihn in Paperless noch nicht gibt.
func (p *Paperless) TagIDs(ctx context.Context) ([]int, error) {
	if p.tag == "" {
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tagID != 0 {
		return []int{p.tagID}, nil
	}

	var found struct {
		Results []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"results"`
	}
	if err := p.getJSON(ctx, "/api/tags/?name__iexact="+url.QueryEscape(p.tag), &found); err != nil {
		return nil, fmt.Errorf("Tag %q nicht abrufbar: %w", p.tag, err)
	}
	for _, t := range found.Results {
		if strings.EqualFold(t.Name, p.tag) {
			p.tagID = t.ID
			return []int{t.ID}, nil
		}
	}

	// Anlegen ohne automatische Zuordnung (matching_algorithm 0 = keine),
	// sonst verteilt Paperless den Tag womoeglich selbst auf andere Dokumente.
	var created struct {
		ID int `json:"id"`
	}
	body, _ := json.Marshal(map[string]any{"name": p.tag, "matching_algorithm": 0})
	if err := p.postJSON(ctx, "/api/tags/", body, &created); err != nil || created.ID == 0 {
		return nil, fmt.Errorf("Tag %q konnte nicht angelegt werden: %v", p.tag, err)
	}
	log.Printf("Paperless: Tag %q angelegt (id %d)", p.tag, created.ID)
	p.tagID = created.ID
	return []int{created.ID}, nil
}

// Upload schickt eine Datei an Paperless und gibt die Aufgaben-ID zurueck,
// unter der Paperless die Verarbeitung meldet. tags sind Tag-IDs, die das
// Dokument nach dem Einlesen traegt.
func (p *Paperless) Upload(ctx context.Context, path, name string, tags []int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}

	// Multipart-Anfrage mit fester Laenge: Kopf, Datei, Abschluss. Die Datei
	// wird direkt von der Platte gestreamt. Die Laenge muss vorher feststehen,
	// denn ohne Content-Length (chunked) kommt bei Paperless keine Datei an
	// ("No file was submitted").
	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	for _, id := range tags {
		if err := mw.WriteField("tags", strconv.Itoa(id)); err != nil {
			return "", err
		}
	}
	if _, err := mw.CreateFormFile("document", name); err != nil {
		return "", err
	}
	tail := "\r\n--" + mw.Boundary() + "--\r\n"
	body := io.MultiReader(bytes.NewReader(head.Bytes()), f, strings.NewReader(tail))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url+"/api/documents/post_document/", body)
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(head.Len()) + st.Size() + int64(len(tail))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	p.auth(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Paperless nicht erreichbar: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("Paperless hat das Dokument abgelehnt (HTTP %d): %s", resp.StatusCode, firstLine(string(raw)))
	}
	// Die Antwort ist die Aufgaben-ID als JSON-String.
	var task string
	if err := json.Unmarshal(raw, &task); err != nil || task == "" {
		return "", fmt.Errorf("unerwartete Antwort von Paperless: %s", firstLine(string(raw)))
	}
	return task, nil
}

// PaperlessResult ist das Ergebnis der Verarbeitung in Paperless.
type PaperlessResult struct {
	OK      bool
	DocURL  string // Link auf das Dokument, wenn angenommen
	Message string // Begruendung, wenn abgelehnt
}

// Follow wartet, bis Paperless die Aufgabe abgeschlossen hat.
func (p *Paperless) Follow(ctx context.Context, task string) (PaperlessResult, error) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		var tasks []struct {
			Status          string  `json:"status"`
			Result          *string `json:"result"`
			RelatedDocument *string `json:"related_document"`
		}
		err := p.getJSON(ctx, "/api/tasks/?task_id="+task, &tasks)
		if err == nil && len(tasks) > 0 {
			t := tasks[0]
			msg := ""
			if t.Result != nil {
				msg = *t.Result
			}
			switch t.Status {
			case "SUCCESS":
				r := PaperlessResult{OK: true, Message: msg}
				if t.RelatedDocument != nil && *t.RelatedDocument != "" {
					r.DocURL = fmt.Sprintf("%s/documents/%s/details", p.url, *t.RelatedDocument)
				}
				return r, nil
			case "FAILURE", "REVOKED":
				return PaperlessResult{OK: false, Message: msg}, nil
			}
		}
		select {
		case <-ctx.Done():
			return PaperlessResult{}, ctx.Err()
		case <-tick.C:
		}
	}
}

func (p *Paperless) auth(req *http.Request) {
	req.Header.Set("Authorization", "Token "+p.token)
	req.Header.Set("Accept", "application/json")
}

func (p *Paperless) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url+path, nil)
	if err != nil {
		return err
	}
	p.auth(req)
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, firstLine(string(raw)))
	}
	return json.Unmarshal(raw, out)
}

func (p *Paperless) postJSON(ctx context.Context, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	p.auth(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, firstLine(string(raw)))
	}
	return json.Unmarshal(raw, out)
}
