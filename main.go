package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

//go:embed static all:templates all:designs
var embedded embed.FS

// defaultDesign is used when an InvoiceRequest omits the design field.
// Keeps existing /generate and /lieferschein clients (and the embedded
// dashboard prior to upgrade) working unchanged.
const defaultDesign = "classic"

// Profile holds sender identity data loaded from a profiles/*.json file.
type Profile struct {
	Name                 string   `json:"name"`
	TaxID                string   `json:"taxID"`
	TaxOffice            string   `json:"taxOffice"` // responsible Finanzamt; §14 UStG does not require it, but letterhead footers conventionally name it
	SenderName           string   `json:"senderName"`
	SenderCompanyLines   []string `json:"senderCompanyLines"`
	SenderStreet         string   `json:"senderStreet"`
	SenderZIP            string   `json:"senderZIP"`
	SenderCity           string   `json:"senderCity"`
	SenderTelephone      string   `json:"senderTelephone"`
	SenderMobilephone    string   `json:"senderMobilephone"`
	SenderEmail          string   `json:"senderEmail"`
	SenderWeb            string   `json:"senderWeb"`
	DefaultBankAccountID string   `json:"defaultBankAccountId"` // key into bankaccounts.json
	Logo                 string   `json:"logo"`
	ShortName            string   `json:"shortName"` // fallback wordmark when logo is missing (e.g. "rico", "frameway")
	VatID                string   `json:"vatID"`
	VatRate              int      `json:"vatRate"` // optional; defaults to 19 when VatID is set
}

// BankAccount holds one bank account, loaded from bankaccounts.json (keyed by
// id). Profiles reference an account by id via DefaultBankAccountID; an
// InvoiceRequest may override that with its own BankAccountID.
type BankAccount struct {
	Label    string `json:"label"`
	IBAN     string `json:"iban"`
	BIC      string `json:"bic"`
	BankName string `json:"bankName"`
	// Holder is the legal account holder name (as registered with the bank).
	// Empty falls back to the invoicing profile's SenderName — correct for
	// accounts held by the same person/entity that invoices, wrong for a
	// shared account (e.g. a GmbH profile using a personal account).
	Holder string `json:"holder"`
}

// Recipient holds saved customer (Empfänger) Stammdaten loaded from a
// recipients/*.json file. The first five fields map 1:1 to the customer*
// fields of an InvoiceRequest; the rest are stored-only metadata that is
// kept for reference and NOT printed on the invoice.
type Recipient struct {
	Company   string `json:"company"`
	Name      string `json:"name"`
	Street    string `json:"street"`
	ZIP       string `json:"zip"`
	City      string `json:"city"`
	VatID     string `json:"vatID"`
	TaxNo     string `json:"taxNo"`
	Register  string `json:"register"`
	Directors string `json:"directors"`
	Email     string `json:"email"`
	Telephone string `json:"telephone"`
	Fax       string `json:"fax"`
}

type LineItem struct {
	Description string `json:"description"`
	UnitPrice   string `json:"unitPrice"`
	Quantity    string `json:"quantity"`
	VatRate     string `json:"vatRate"` // "", "7", or "19"
	Unit        string `json:"unit"`    // optional display unit appended after the quantity, e.g. "Std." or "Stk."
	Note        string `json:"note"`    // optional free-text description, rendered under the item title

	// Optional per-line discount (Nachlass). DiscountKind selects how
	// DiscountValue is interpreted; empty kind/value means no discount.
	DiscountValue string `json:"discountValue"` // "10" (percent) or "9.00" (amount)
	DiscountKind  string `json:"discountKind"`  // "percent" | "amount" | ""

	// Computed for template rendering only (never read from the request).
	HasDiscount       bool   `json:"-"`
	DiscountLabel     string `json:"-"` // e.g. "10\,\%" for percent; empty for fixed amount
	DiscountAmountStr string `json:"-"` // positive discount amount in €, e.g. "9.00"
	DiscountCents     int64  `json:"-"` // same discount in integer cents, e.g. 900 — designs that
	//                                     render the discount as a column subtract this from the
	//                                     line total, and cents avoids re-parsing money in LaTeX.
}

// VatBreakdown holds the aggregated net/vat/gross amounts for one VAT rate.
type VatBreakdown struct {
	Rate       int    // e.g. 0, 7, 19
	NetCents   int64  // net sum for this rate in cents
	VatCents   int64  // VAT amount for this rate in cents
	GrossCents int64  // gross = net + vat in cents
	NetStr     string // "1234.56"
	VatStr     string // "234.56"
	GrossStr   string // "1469.12"
}

type InvoiceRequest struct {
	ProfileKey        string     `json:"profileKey"`
	Design            string     `json:"design"`
	InvoiceDate       string     `json:"invoiceDate"`
	PayDate           string     `json:"payDate"`
	InvoiceReference  string     `json:"invoiceReference"`
	InvoiceSalutation string     `json:"invoiceSalutation"`
	InvoiceText       string     `json:"invoiceText"`
	InvoiceEnclosures string     `json:"invoiceEnclosures"`
	InvoiceClosing    string     `json:"invoiceClosing"`
	SignatureName     string     `json:"signatureName"` // who signs; empty falls back to the profile's SenderName
	CustomerCompany   string     `json:"customerCompany"`
	CustomerName      string     `json:"customerName"`
	CustomerStreet    string     `json:"customerStreet"`
	CustomerZIP       string     `json:"customerZIP"`
	CustomerCity      string     `json:"customerCity"`
	CustomerNumber    string     `json:"customerNumber"` // optional; only the lexware design prints it ("Kundennr.")
	ProjectTitle      string     `json:"projectTitle"`
	ServiceDateNote   string     `json:"serviceDateNote"` // §14 Abs. 4 Nr. 6 UStG: overrides the default "service date = invoice date" line when the actual Leistungszeitraum differs (e.g. a backdated/retroactive invoice)
	UseVat            bool       `json:"useVat"`
	HideQR            bool       `json:"hideQR"`           // when true, designs suppress the QR-code block. Default false = QR rendered.
	Language          string     `json:"language"`         // "de" (default) or "en". Empty => "de".
	DecimalSeparator  string     `json:"decimalSeparator"` // "comma" (default, EUR) or "dot". Empty => "comma".
	PaymentMode       string     `json:"paymentMode"`      // "transfer" (default) | "cash_due" | "cash_paid"
	CashPaidDate      string     `json:"cashPaidDate"`     // ISO or DE date string, only used when paymentMode=cash_paid
	Clauses           []string   `json:"clauses"`          // any of: "warranty_excluded", "retention_of_title", "late_fee_warning"
	BankAccountID     string     `json:"bankAccountId"`    // key into bankaccounts.json; empty => profile's DefaultBankAccountID
	Items             []LineItem `json:"items"`
	// Optional counterclaim offset (Aufrechnung), gross, deducted AFTER the
	// invoice total: it lowers the amount to pay, never the taxable Entgelt
	// (a negative line item would wrongly cut the VAT of the items).
	OffsetLabel  string `json:"offsetLabel"`
	OffsetAmount string `json:"offsetAmount"` // positive, e.g. "95.00"
}

// TemplateData is passed to the LaTeX templates. All string fields are
// pre-escaped for LaTeX, except SenderEmail and SenderWeb which are
// used inside \href / \url and handled by the hyperref/url packages.
type TemplateData struct {
	TaxID             string
	TaxOffice         string
	SenderFirm        string // profile.name — the registered firm name, rendered above the address lines
	SenderName        string
	SenderCompany     string
	SenderStreet      string
	SenderZIP         string
	SenderCity        string
	SenderTelephone   string
	SenderMobilephone string
	SenderEmail       string
	SenderWeb         string
	AccountRCPT       string
	AccountIBAN       string
	AccountBIC        string
	AccountBankName   string
	VatID             string
	VatRate           int
	InvoiceDate       string
	PayDate           string
	InvoiceReference  string
	InvoiceSalutation string
	InvoiceText       string
	InvoiceEnclosures string
	InvoiceClosing    string
	SignatureName     string
	CustomerCompany   string
	CustomerName      string
	CustomerStreet    string
	CustomerZIP       string
	CustomerCity      string
	CustomerNumber    string
	ProjectTitle      string
	ServiceDateNote   string
	Items             []LineItem

	// VAT breakdown — computed per request, see computeVatBreakdown.
	VatBreakdown        []VatBreakdown
	NetTotalStr         string // sum of all net amounts  e.g. "350.00"
	VatTotalStr         string // sum of all VAT amounts  e.g.  "48.50"
	VatTotalCents       int64  // same, in cents — classic feeds it to Corff's VAT counter
	GrossTotalStr       string // gross total             e.g. "398.50"
	HasMultipleVatRates bool   // true when >1 distinct non-zero rate appears
	HasAnyVat           bool   // true when useVat=true and at least one item has vatRate>0
	HasOffset           bool   // true when offsetAmount > 0
	OffsetLabel         string // escaped
	OffsetAmountStr     string // e.g. "95.00"
	PayableTotalStr     string // gross total minus offset

	// Branding — designs use these to render a logo image or a wordmark fallback.
	ShortName    string // profile.shortName, escaped for LaTeX; intended as wordmark when HasLogo is false
	HasLogo      bool   // true when logo file was found and copied to tmpDir as logo.png
	HasSenderWeb bool   // true when the profile has a website (\senderWeb wraps \url, so designs can't test it with \ifdefempty)
	HasTaxOffice bool   // true when the profile names a responsible Finanzamt (designs drop the footer row otherwise)

	// QR-Code visibility (per-request UI toggle).
	ShowQR bool // true when the design should render the QR-code block. Mirrors !req.HideQR.

	// HasQRFile is true when a real EPC/Girocode QR image (epc-qr.png) was
	// rendered into the build dir. Designs branch on \ifHasQRFile to
	// \includegraphics it; when false they fall back to a placeholder.
	HasQRFile bool

	// Output language. Default: German. English when req.Language == "en".
	IsEnglish bool

	// CommaDecimal selects the decimal mark for amount DISPLAY: true => German
	// comma (default for EUR), false => dot. Display-only — FP arithmetic and
	// the EPC QR always use the dot form.
	CommaDecimal bool

	// Project title visibility.
	HasProjectTitle bool // true when req.ProjectTitle != ""

	// Service-date note visibility (§14 Abs. 4 Nr. 6 UStG override).
	HasServiceDateNote bool // true when req.ServiceDateNote != ""

	// Payment mode flags — exactly one is true per request.
	PaymentMode       string // "transfer" | "cash_due" | "cash_paid"
	IsPaymentTransfer bool
	IsPaymentCashDue  bool
	IsPaymentCashPaid bool
	CashPaidDate      string // latex-escaped date shown in cash_paid receipts

	// Optional legal clause flags.
	ShowWarrantyExcluded bool
	ShowRetentionOfTitle bool
	ShowLateFeeWarning   bool
}

// Design describes one visual layout variant. The actual .tex/.sty/.def
// files live under designs/<Key>/ inside the embedded FS; design.json
// supplies the human-readable metadata loaded by loadDesigns.
type Design struct {
	Key         string   `json:"key"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Supports    []string `json:"supports"`
}

var profiles = map[string]*Profile{}
var designs = map[string]*Design{}

// bankAccounts holds every bank account, loaded once from bankaccounts.json.
// Read-only after startup, like profiles/designs, so no mutex needed.
var bankAccounts = map[string]*BankAccount{}

// recipients is mutated at runtime via the save/delete endpoints, so unlike
// profiles/designs it must be guarded. recipientDir is where files are read
// from and written to.
const recipientDir = "recipients"

var (
	recipientsMu sync.RWMutex
	recipients   = map[string]*Recipient{}
)

// invoices holds saved invoices, keyed by the slugified invoice number. Each
// stored value is the full InvoiceRequest, so loading one repopulates the
// dashboard form for editing. Like recipients it is mutated at runtime via the
// save/update/delete endpoints, so it is mutex-guarded. invoiceDir is a var
// (not const) so tests can redirect it to a temp directory.
var invoiceDir = "invoices"

var (
	invoicesMu sync.RWMutex
	invoices   = map[string]*InvoiceRequest{}
)

func main() {
	if err := loadProfiles("profiles"); err != nil {
		log.Printf("warning: could not load profiles: %v", err)
	}
	if err := loadDesigns("designs"); err != nil {
		log.Printf("warning: could not load designs: %v", err)
	}
	if err := loadBankAccounts("bankaccounts.json"); err != nil {
		log.Printf("warning: could not load bank accounts: %v", err)
	}
	if err := loadRecipients(recipientDir); err != nil {
		log.Printf("warning: could not load recipients: %v", err)
	}
	if err := loadInvoices(invoiceDir); err != nil {
		log.Printf("warning: could not load invoices: %v", err)
	}

	mux := http.NewServeMux()

	staticFS, _ := fs.Sub(embedded, "static")
	mux.Handle("/", http.FileServer(http.FS(staticFS)))
	mux.HandleFunc("GET /api/profiles", handleProfiles)
	mux.HandleFunc("GET /api/profiles/{key}", handleProfile)
	mux.HandleFunc("GET /api/bankaccounts", handleBankAccounts)
	mux.HandleFunc("GET /api/recipients", handleRecipients)
	mux.HandleFunc("GET /api/recipients/{key}", handleRecipient)
	mux.HandleFunc("POST /api/recipients", handleSaveRecipient)
	mux.HandleFunc("DELETE /api/recipients/{key}", handleDeleteRecipient)
	mux.HandleFunc("GET /api/designs", handleDesigns)
	mux.HandleFunc("GET /api/designs/{key}", handleDesign)
	mux.HandleFunc("GET /api/invoices", handleInvoices)
	mux.HandleFunc("GET /api/invoices/{key}", handleInvoice)
	mux.HandleFunc("GET /api/next-reference", handleNextReference)
	mux.HandleFunc("POST /api/invoices", handleSaveInvoice)
	mux.HandleFunc("PUT /api/invoices/{key}", handleUpdateInvoice)
	mux.HandleFunc("DELETE /api/invoices/{key}", handleDeleteInvoice)
	mux.HandleFunc("POST /generate", handleGenerate)
	mux.HandleFunc("POST /lieferschein", handleLieferschein)

	log.Println("Listening on http://localhost:8080")
	log.Fatal(http.ListenAndServe(":8080", mux))
}

func loadProfiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			log.Printf("skipping %s: %v", e.Name(), err)
			continue
		}
		var p Profile
		if err := json.Unmarshal(data, &p); err != nil {
			log.Printf("skipping %s (invalid JSON): %v", e.Name(), err)
			continue
		}
		key := strings.TrimSuffix(e.Name(), ".json")
		profiles[key] = &p
		log.Printf("loaded profile %q (%s)", key, p.Name)
	}
	return nil
}

// loadBankAccounts reads bankaccounts.json (a single map[id]BankAccount file)
// into the global bankAccounts store.
func loadBankAccounts(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &bankAccounts)
}

func handleBankAccounts(w http.ResponseWriter, r *http.Request) {
	type summary struct {
		Key      string `json:"key"`
		Label    string `json:"label"`
		BankName string `json:"bankName"`
	}
	list := make([]summary, 0, len(bankAccounts))
	for k, a := range bankAccounts {
		list = append(list, summary{Key: k, Label: a.Label, BankName: a.BankName})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Label < list[j].Label })
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

func handleProfiles(w http.ResponseWriter, r *http.Request) {
	type summary struct {
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	list := make([]summary, 0, len(profiles))
	for k, p := range profiles {
		list = append(list, summary{Key: k, Name: p.Name})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

func handleProfile(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	p, ok := profiles[key]
	if !ok {
		http.Error(w, "profile not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(p)
}

func loadRecipients(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // no recipients saved yet — not an error
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			log.Printf("skipping %s: %v", e.Name(), err)
			continue
		}
		var rcpt Recipient
		if err := json.Unmarshal(data, &rcpt); err != nil {
			log.Printf("skipping %s (invalid JSON): %v", e.Name(), err)
			continue
		}
		key := strings.TrimSuffix(e.Name(), ".json")
		recipients[key] = &rcpt
		log.Printf("loaded recipient %q (%s)", key, recipientLabel(&rcpt))
	}
	return nil
}

// recipientLabel returns the company name, falling back to the contact name.
func recipientLabel(r *Recipient) string {
	if strings.TrimSpace(r.Company) != "" {
		return r.Company
	}
	return r.Name
}

// slugify turns an arbitrary label into a filesystem- and URL-safe key
// containing only [a-z0-9-]. This is the sole defense against path traversal
// for the recipient files, so it must never emit "/", "." or "..".
func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		case r == 'ä':
			b.WriteString("ae")
			prevDash = false
		case r == 'ö':
			b.WriteString("oe")
			prevDash = false
		case r == 'ü':
			b.WriteString("ue")
			prevDash = false
		case r == 'ß':
			b.WriteString("ss")
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteRune('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func handleRecipients(w http.ResponseWriter, r *http.Request) {
	type summary struct {
		Key   string `json:"key"`
		Label string `json:"label"`
	}
	recipientsMu.RLock()
	list := make([]summary, 0, len(recipients))
	for k, rcpt := range recipients {
		list = append(list, summary{Key: k, Label: recipientLabel(rcpt)})
	}
	recipientsMu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

func handleRecipient(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	recipientsMu.RLock()
	rcpt, ok := recipients[key]
	recipientsMu.RUnlock()
	if !ok {
		http.Error(w, "recipient not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rcpt)
}

func handleSaveRecipient(w http.ResponseWriter, r *http.Request) {
	var rcpt Recipient
	if err := json.NewDecoder(r.Body).Decode(&rcpt); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(rcpt.Name) == "" && strings.TrimSpace(rcpt.Company) == "" {
		http.Error(w, "Firma oder Name erforderlich", http.StatusBadRequest)
		return
	}
	key := slugify(recipientLabel(&rcpt))
	if key == "" {
		http.Error(w, "konnte keinen gültigen Schlüssel ableiten", http.StatusBadRequest)
		return
	}

	data, err := json.MarshalIndent(&rcpt, "", "  ")
	if err != nil {
		http.Error(w, "encode error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.MkdirAll(recipientDir, 0o755); err != nil {
		http.Error(w, "konnte Verzeichnis nicht anlegen: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(filepath.Join(recipientDir, key+".json"), append(data, '\n'), 0o644); err != nil {
		http.Error(w, "konnte nicht speichern: "+err.Error(), http.StatusInternalServerError)
		return
	}

	recipientsMu.Lock()
	recipients[key] = &rcpt
	recipientsMu.Unlock()
	log.Printf("saved recipient %q (%s)", key, recipientLabel(&rcpt))

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Key   string `json:"key"`
		Label string `json:"label"`
	}{Key: key, Label: recipientLabel(&rcpt)})
}

func handleDeleteRecipient(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	// Re-slugify defensively: the path key must round-trip to itself, else
	// it never matched a real file and could be a traversal attempt.
	if key == "" || key != slugify(key) {
		http.Error(w, "ungültiger Schlüssel", http.StatusBadRequest)
		return
	}
	recipientsMu.Lock()
	_, ok := recipients[key]
	if ok {
		delete(recipients, key)
	}
	recipientsMu.Unlock()
	if !ok {
		http.Error(w, "recipient not found", http.StatusNotFound)
		return
	}
	if err := os.Remove(filepath.Join(recipientDir, key+".json")); err != nil && !os.IsNotExist(err) {
		http.Error(w, "konnte nicht löschen: "+err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("deleted recipient %q", key)
	w.WriteHeader(http.StatusNoContent)
}

// loadInvoices reads every invoices/*.json into the in-memory map at startup.
// A missing directory is not an error (no invoices saved yet).
func loadInvoices(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			log.Printf("skipping %s: %v", e.Name(), err)
			continue
		}
		var req InvoiceRequest
		if err := json.Unmarshal(data, &req); err != nil {
			log.Printf("skipping %s (invalid JSON): %v", e.Name(), err)
			continue
		}
		key := strings.TrimSuffix(e.Name(), ".json")
		invoices[key] = &req
		log.Printf("loaded invoice %q (%s)", key, invoiceLabel(&req))
	}
	return nil
}

// invoiceLabel renders a human-readable list label: "<Nr.> — <Kunde>".
func invoiceLabel(req *InvoiceRequest) string {
	customer := strings.TrimSpace(req.CustomerCompany)
	if customer == "" {
		customer = strings.TrimSpace(req.CustomerName)
	}
	ref := strings.TrimSpace(req.InvoiceReference)
	switch {
	case ref != "" && customer != "":
		return ref + " — " + customer
	case ref != "":
		return ref
	case customer != "":
		return customer
	default:
		return "(ohne Nummer)"
	}
}

func handleInvoices(w http.ResponseWriter, r *http.Request) {
	type summary struct {
		Key   string `json:"key"`
		Label string `json:"label"`
	}
	invoicesMu.RLock()
	list := make([]summary, 0, len(invoices))
	for k, req := range invoices {
		list = append(list, summary{Key: k, Label: invoiceLabel(req)})
	}
	invoicesMu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

func handleInvoice(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	invoicesMu.RLock()
	req, ok := invoices[key]
	invoicesMu.RUnlock()
	if !ok {
		http.Error(w, "invoice not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(req)
}

// nextInvoiceReference returns "<YYYYMM>-<n>", where n continues the profile's
// own sequence: the highest number after the last "-" among that profile's
// saved invoices, plus one. § 14 Abs. 4 Nr. 4 UStG wants a unique, fortlaufende
// number per issuer; gaps are allowed (UStAE 14.5 Abs. 10). The store key is
// global across profiles, so a number another profile already holds is skipped
// rather than colliding.
func nextInvoiceReference(profileKey string, now time.Time) string {
	invoicesMu.RLock()
	defer invoicesMu.RUnlock()
	n := 0
	for _, req := range invoices {
		if req.ProfileKey != profileKey {
			continue
		}
		ref := strings.TrimSpace(req.InvoiceReference)
		if v, err := strconv.Atoi(ref[strings.LastIndex(ref, "-")+1:]); err == nil && v > n {
			n = v
		}
	}
	prefix := now.Format("200601")
	for {
		n++
		ref := fmt.Sprintf("%s-%d", prefix, n)
		if _, taken := invoices[slugify(ref)]; !taken {
			return ref
		}
	}
}

func handleNextReference(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("profile")
	if _, ok := profiles[key]; !ok {
		http.Error(w, "unbekanntes Profil", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"reference": nextInvoiceReference(key, time.Now())})
}

// handleSaveInvoice creates a new stored invoice. It refuses (409 Conflict) to
// overwrite an existing number — editing an existing invoice goes through
// handleUpdateInvoice (PUT). This guards against silently clobbering a
// different invoice that happens to share a number.
func handleSaveInvoice(w http.ResponseWriter, r *http.Request) {
	req, key, ok := decodeInvoice(w, r)
	if !ok {
		return
	}
	invoicesMu.RLock()
	_, exists := invoices[key]
	invoicesMu.RUnlock()
	if exists {
		http.Error(w, fmt.Sprintf("Rechnungsnummer %q existiert bereits. Zum Ändern die gespeicherte Rechnung laden und erneut speichern.", req.InvoiceReference), http.StatusConflict)
		return
	}
	persistInvoice(w, req, key)
}

// handleUpdateInvoice overwrites an existing stored invoice identified by the
// path key. The invoice number in the body must slugify to the same key, so a
// renamed number can't accidentally overwrite an unrelated record.
func handleUpdateInvoice(w http.ResponseWriter, r *http.Request) {
	pathKey := r.PathValue("key")
	if pathKey == "" || pathKey != slugify(pathKey) {
		http.Error(w, "ungültiger Schlüssel", http.StatusBadRequest)
		return
	}
	req, bodyKey, ok := decodeInvoice(w, r)
	if !ok {
		return
	}
	if bodyKey != pathKey {
		http.Error(w, "Rechnungsnummer im Body passt nicht zum Pfad — zum Umbenennen neu speichern", http.StatusBadRequest)
		return
	}
	persistInvoice(w, req, pathKey)
}

// decodeInvoice parses an InvoiceRequest from the body and derives its key.
// It writes an error response and returns ok=false on any validation failure.
func decodeInvoice(w http.ResponseWriter, r *http.Request) (req InvoiceRequest, key string, ok bool) {
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return req, "", false
	}
	if strings.TrimSpace(req.InvoiceReference) == "" {
		http.Error(w, "Rechnungsnummer erforderlich, um eine Rechnung zu speichern", http.StatusBadRequest)
		return req, "", false
	}
	key = slugify(req.InvoiceReference)
	if key == "" {
		http.Error(w, "konnte keinen gültigen Schlüssel aus der Rechnungsnummer ableiten", http.StatusBadRequest)
		return req, "", false
	}
	return req, key, true
}

// persistInvoice writes the invoice to disk and updates the in-memory map.
func persistInvoice(w http.ResponseWriter, req InvoiceRequest, key string) {
	data, err := json.MarshalIndent(&req, "", "  ")
	if err != nil {
		http.Error(w, "encode error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.MkdirAll(invoiceDir, 0o755); err != nil {
		http.Error(w, "konnte Verzeichnis nicht anlegen: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(filepath.Join(invoiceDir, key+".json"), append(data, '\n'), 0o644); err != nil {
		http.Error(w, "konnte nicht speichern: "+err.Error(), http.StatusInternalServerError)
		return
	}
	stored := req
	invoicesMu.Lock()
	invoices[key] = &stored
	invoicesMu.Unlock()
	log.Printf("saved invoice %q (%s)", key, invoiceLabel(&stored))

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Key   string `json:"key"`
		Label string `json:"label"`
	}{Key: key, Label: invoiceLabel(&stored)})
}

func handleDeleteInvoice(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" || key != slugify(key) {
		http.Error(w, "ungültiger Schlüssel", http.StatusBadRequest)
		return
	}
	invoicesMu.Lock()
	_, ok := invoices[key]
	if ok {
		delete(invoices, key)
	}
	invoicesMu.Unlock()
	if !ok {
		http.Error(w, "invoice not found", http.StatusNotFound)
		return
	}
	if err := os.Remove(filepath.Join(invoiceDir, key+".json")); err != nil && !os.IsNotExist(err) {
		http.Error(w, "konnte nicht löschen: "+err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("deleted invoice %q", key)
	w.WriteHeader(http.StatusNoContent)
}

func loadDesigns(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		manifest := filepath.Join(dir, e.Name(), "design.json")
		data, err := os.ReadFile(manifest)
		if err != nil {
			log.Printf("skipping design %q: no design.json (%v)", e.Name(), err)
			continue
		}
		var d Design
		if err := json.Unmarshal(data, &d); err != nil {
			log.Printf("skipping design %q (invalid JSON): %v", e.Name(), err)
			continue
		}
		d.Key = e.Name()
		designs[d.Key] = &d
		log.Printf("loaded design %q (%s)", d.Key, d.Name)
	}
	return nil
}

func handleDesigns(w http.ResponseWriter, r *http.Request) {
	list := make([]Design, 0, len(designs))
	for _, d := range designs {
		list = append(list, *d)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

func handleDesign(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	d, ok := designs[key]
	if !ok {
		http.Error(w, "design not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(d)
}

// designSupports reports whether design d covers the given docType.
// An empty supports slice is treated as "supports all" for backwards-compat
// with hand-authored design.json files that omit the field.
func designSupports(d *Design, docType string) bool {
	if len(d.Supports) == 0 {
		return true
	}
	for _, s := range d.Supports {
		if s == docType {
			return true
		}
	}
	return false
}

func handleGenerate(w http.ResponseWriter, r *http.Request) {
	handleDoc(w, r, "invoice")
}

func handleLieferschein(w http.ResponseWriter, r *http.Request) {
	handleDoc(w, r, "lieferschein")
}

// docConfig is the per-docType build recipe. The build copies the mainTex
// plus every other file in designs/<designKey>/ except design.json and
// other docTypes' mainTex files, so each design ships only what it needs.
type docConfig struct {
	mainTexName string // file name only, e.g. "_main.tex"
	itemsTmpl   string // shared template path inside embedded FS, e.g. "templates/_invoice.tex.tmpl"
	itemsOut    string // rendered snippet file name written into the build dir
	outputPDF   string // pdflatex output name (derived from \jobname)
	filePrefix  string // HTTP download filename prefix
}

var docConfigs = map[string]docConfig{
	"invoice": {
		mainTexName: "_main.tex",
		itemsTmpl:   "templates/_invoice.tex.tmpl",
		itemsOut:    "_invoice.tex",
		outputPDF:   "_main.pdf",
		filePrefix:  "rechnung",
	},
	"lieferschein": {
		mainTexName: "_lieferschein_main.tex",
		itemsTmpl:   "templates/_lieferschein_items.tex.tmpl",
		itemsOut:    "_lieferschein_items.tex",
		outputPDF:   "_lieferschein_main.pdf",
		filePrefix:  "lieferschein",
	},
}

// otherDocMainTeXNames returns the mainTexName of every docType *other*
// than the one currently being built, so the build dir for an invoice
// doesn't get polluted with the lieferschein's _lieferschein_main.tex.
func otherDocMainTeXNames(currentDocType string) map[string]bool {
	excluded := map[string]bool{}
	for k, c := range docConfigs {
		if k != currentDocType {
			excluded[c.mainTexName] = true
		}
	}
	return excluded
}

func handleDoc(w http.ResponseWriter, r *http.Request, docType string) {
	var req InvoiceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
		return
	}
	p, ok := profiles[req.ProfileKey]
	if !ok {
		http.Error(w, "unknown profile: "+req.ProfileKey, http.StatusBadRequest)
		return
	}

	// Resolve design key with backwards-compat fallback. An empty field
	// keeps the pre-refactor request shape valid.
	designKey := req.Design
	if designKey == "" {
		designKey = defaultDesign
	}
	d, ok := designs[designKey]
	if !ok {
		http.Error(w, "unknown design: "+designKey, http.StatusBadRequest)
		return
	}
	if !designSupports(d, docType) {
		http.Error(w, fmt.Sprintf("design %q does not support %s", designKey, docType), http.StatusBadRequest)
		return
	}

	cfg := docConfigs[docType]
	pdfPath, cleanup, err := buildDocument(req, p, cfg, designKey, docType)
	defer cleanup()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	f, err := os.Open(pdfPath)
	if err != nil {
		http.Error(w, "could not read PDF: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()

	filename := fmt.Sprintf("%s-%s.pdf", cfg.filePrefix, req.InvoiceReference)
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	io.Copy(w, f)
}

// parseCents converts a decimal string amount to integer cents.
// "150.00" → 15000, "8" → 800, "0.5" → 50.
// On parse failure it returns 0 and logs a warning.
func parseCents(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	parts := strings.SplitN(s, ".", 2)
	intPart, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		log.Printf("parseCents: cannot parse integer part of %q: %v", s, err)
		return 0
	}
	cents := intPart * 100
	if len(parts) == 2 {
		frac := parts[1]
		// Normalise to exactly 2 decimal digits.
		switch len(frac) {
		case 0:
			// nothing
		case 1:
			frac += "0"
		default:
			frac = frac[:2]
		}
		fracVal, err := strconv.ParseInt(frac, 10, 64)
		if err != nil {
			log.Printf("parseCents: cannot parse fractional part of %q: %v", s, err)
			return cents
		}
		if intPart < 0 {
			cents -= fracVal
		} else {
			cents += fracVal
		}
	}
	return cents
}

// formatCents converts integer cents back to a decimal string with 2 places.
// 15000 → "150.00", 234 → "2.34".
func formatCents(c int64) string {
	neg := c < 0
	if neg {
		c = -c
	}
	s := fmt.Sprintf("%d.%02d", c/100, c%100)
	if neg {
		return "-" + s
	}
	return s
}

// roundHalfUp rounds x to the nearest integer, with ties going away from zero
// (kaufmännische Rundung / standard German invoice rounding).
func roundHalfUp(x float64) int64 {
	return int64(math.Floor(x + 0.5))
}

// lineDiscountCents returns the discount amount (in € cents) for a single line,
// given that line's net before discount. A percentage discount is rounded
// kaufmännisch; a fixed amount is capped at the line net so a line can never go
// negative. Returns 0 when no discount is set.
func lineDiscountCents(item LineItem, lineNetCents int64) int64 {
	v := strings.TrimSpace(item.DiscountValue)
	if v == "" {
		return 0
	}
	switch item.DiscountKind {
	case "percent":
		p, err := strconv.ParseFloat(v, 64)
		if err != nil || p <= 0 {
			return 0
		}
		if p > 100 {
			p = 100
		}
		return roundHalfUp(float64(lineNetCents) * p / 100.0)
	case "amount":
		c := parseCents(v)
		if c < 0 {
			c = 0
		}
		if c > lineNetCents {
			c = lineNetCents
		}
		return c
	}
	return 0
}

// computeVatBreakdown aggregates per-item net/vat/gross amounts grouped by VAT
// rate and returns them sorted by rate ascending.
func computeVatBreakdown(items []LineItem, useVat bool) []VatBreakdown {
	type accumulator struct {
		netCents int64
		vatCents int64
	}
	rateMap := map[int]*accumulator{}

	for _, item := range items {
		unitCents := parseCents(item.UnitPrice)
		qtyCents := parseCents(item.Quantity)
		// Fixed-point multiply: unitCents (€ cents) × qtyCents (hundredths of a
		// unit) ÷ 100 = line net in € cents.
		lineNetCents := unitCents * qtyCents / 100

		// Apply the per-line discount BEFORE VAT: the discounted net is the
		// taxable base (Entgelt, §10 UStG), so VAT must be computed on it.
		lineNetCents -= lineDiscountCents(item, lineNetCents)

		rate := 0
		if useVat && item.VatRate != "" {
			r, err := strconv.Atoi(strings.TrimSpace(item.VatRate))
			if err != nil {
				log.Printf("computeVatBreakdown: invalid vatRate %q: %v", item.VatRate, err)
			} else {
				rate = r
			}
		}

		if _, ok := rateMap[rate]; !ok {
			rateMap[rate] = &accumulator{}
		}
		rateMap[rate].netCents += lineNetCents
	}

	// MwSt einmal je Steuersatz auf die Nettosumme, abgerundet (Integer-Division
	// schneidet gegen null ab). Das UStG schreibt keine Rundung vor (EuGH
	// C-484/06); geschuldet wird ohnehin auf das Entgelt (§§ 13, 16 UStG), und nur
	// ein ZU HOHER Ausweis wäre nach § 14c UStG zusätzlich geschuldet — Abrunden
	// weist daher nie zu viel aus. Je Satz statt je Zeile, damit sich die
	// Abrundung nicht über viele Positionen aufsummiert (Verlust < 1 Cent je Satz).
	for rate, acc := range rateMap {
		acc.vatCents = acc.netCents * int64(rate) / 100
	}

	// Collect and sort by rate ascending.
	rates := make([]int, 0, len(rateMap))
	for r := range rateMap {
		rates = append(rates, r)
	}
	sort.Ints(rates)

	breakdown := make([]VatBreakdown, 0, len(rates))
	for _, r := range rates {
		acc := rateMap[r]
		gross := acc.netCents + acc.vatCents
		breakdown = append(breakdown, VatBreakdown{
			Rate:       r,
			NetCents:   acc.netCents,
			VatCents:   acc.vatCents,
			GrossCents: gross,
			NetStr:     formatCents(acc.netCents),
			VatStr:     formatCents(acc.vatCents),
			GrossStr:   formatCents(gross),
		})
	}
	return breakdown
}

func buildDocument(req InvoiceRequest, p *Profile, cfg docConfig, designKey, docType string) (pdfPath string, cleanup func(), err error) {
	noop := func() {}

	tmpDir, err := os.MkdirTemp("", "rechnung-*")
	if err != nil {
		return "", noop, fmt.Errorf("create temp dir: %w", err)
	}
	cleanup = func() { os.RemoveAll(tmpDir) }
	// ponytail: RECHNUNG_KEEP_BUILD=1 keeps the build dir (path logged) so the
	// LaTeX log and generated .tex are inspectable when a layout goes wrong.
	if os.Getenv("RECHNUNG_KEEP_BUILD") != "" {
		log.Printf("keeping build dir %s", tmpDir)
		cleanup = noop
	}

	// Copy every file the design ships, so designs can include arbitrary
	// .sty/.def/.tex/.png assets without registering them anywhere.
	// design.json is metadata and gets excluded; other docTypes' mainTex
	// files are also excluded to keep the build dir lean and avoid
	// surprising \input chains.
	designDir := "designs/" + designKey + "/"
	entries, err := embedded.ReadDir(strings.TrimSuffix(designDir, "/"))
	if err != nil {
		return "", cleanup, fmt.Errorf("read design dir %s: %w", designDir, err)
	}
	excluded := otherDocMainTeXNames(docType)
	excluded["design.json"] = true
	for _, e := range entries {
		if e.IsDir() || excluded[e.Name()] {
			continue
		}
		data, err := embedded.ReadFile(designDir + e.Name())
		if err != nil {
			return "", cleanup, fmt.Errorf("read embedded %s%s: %w", designDir, e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, e.Name()), data, 0644); err != nil {
			return "", cleanup, fmt.Errorf("write %s: %w", e.Name(), err)
		}
	}
	// The mainTex must exist; surface a clearer error if the design forgot it.
	if _, err := os.Stat(filepath.Join(tmpDir, cfg.mainTexName)); err != nil {
		return "", cleanup, fmt.Errorf("design %q is missing required %s", designKey, cfg.mainTexName)
	}

	// Copy the profile's logo into the temp dir as logo.png. Missing logo
	// is non-fatal: designs can branch on \ifHasLogo and render the
	// profile.shortName wordmark as fallback. Designs that hard-require
	// the file (e.g. classic uses \includegraphics{logo.png} unconditionally)
	// will fail at LaTeX-build with a missing-file error — preferred over a
	// 500 at the HTTP layer because the LaTeX log shows which design needs it.
	hasLogo := false
	if p.Logo != "" {
		logoData, lerr := os.ReadFile(filepath.Join("logos", p.Logo))
		if lerr == nil {
			if werr := os.WriteFile(filepath.Join(tmpDir, "logo.png"), logoData, 0644); werr != nil {
				return "", cleanup, fmt.Errorf("write logo: %w", werr)
			}
			hasLogo = true
		} else {
			log.Printf("logo %q for profile %q not found; falling back to shortName wordmark", p.Logo, req.ProfileKey)
		}
	}

	// Build SenderCompany from lines joined with LaTeX newline.
	companyLines := make([]string, len(p.SenderCompanyLines))
	for i, l := range p.SenderCompanyLines {
		companyLines[i] = latexEscape(l)
	}

	// Compute VAT breakdown first so item rendering can decide whether a
	// per-line VAT label adds information (only when rates are mixed).
	vatBreakdown := computeVatBreakdown(req.Items, req.UseVat)
	log.Printf("VAT breakdown for %s: %+v", req.InvoiceReference, vatBreakdown)

	// Aggregate totals.
	var totalNetCents, totalVatCents int64
	nonZeroRates := map[int]struct{}{}
	for _, b := range vatBreakdown {
		totalNetCents += b.NetCents
		totalVatCents += b.VatCents
		if b.Rate > 0 {
			nonZeroRates[b.Rate] = struct{}{}
		}
	}
	totalGrossCents := totalNetCents + totalVatCents
	offsetCents := parseCents(req.OffsetAmount)
	if offsetCents < 0 {
		offsetCents = -offsetCents
	}
	payableCents := totalGrossCents - offsetCents
	hasAnyVat := req.UseVat && len(nonZeroRates) > 0
	hasMultipleVatRates := len(nonZeroRates) > 1

	// singleVatRate is the one rate handed to designs that render VAT as a
	// single summary (classic lets Corff's invoice env compute net/MwSt/gross
	// natively) — set only when exactly one non-zero rate applies. Mixed-rate
	// invoices keep 0 and fall back to a per-rate breakdown table.
	singleVatRate := 0
	if hasAnyVat && !hasMultipleVatRates {
		for r := range nonZeroRates {
			singleVatRate = r
		}
	}

	// Escape line item descriptions. The per-line "(19% MwSt.)" label is added
	// only when the invoice mixes rates — a single-rate invoice stays clean and
	// shows the rate once in the summary.
	escapedItems := make([]LineItem, len(req.Items))
	for i, item := range req.Items {
		esc := LineItem{
			Description: itemDescription(item, req.UseVat && hasMultipleVatRates),
			// Normalise to two decimals: the dashboard's number input yields
			// "480" for a whole-euro price, which LaTeX then printed as "480"
			// next to "350,00" in the same table. Cents are the canonical unit
			// everywhere else, so round-trip through them here too.
			UnitPrice: formatCents(parseCents(item.UnitPrice)),
			Quantity:  item.Quantity,
			VatRate:   item.VatRate,
			Unit:      latexEscape(item.Unit),
		}
		// Per-line discount display: compute the discount amount against the
		// undiscounted line net so the invoice shows full price minus Nachlass.
		lineNetCents := parseCents(item.UnitPrice) * parseCents(item.Quantity) / 100
		if dc := lineDiscountCents(item, lineNetCents); dc > 0 {
			esc.HasDiscount = true
			esc.DiscountAmountStr = formatCents(dc)
			esc.DiscountCents = dc
			if item.DiscountKind == "percent" {
				// Pass just the (escaped) number; each design's \FeeDiscount
				// macro appends the "%" sign so the percent rate is shown.
				esc.DiscountLabel = latexEscape(strings.TrimSpace(item.DiscountValue))
			}
		}
		escapedItems[i] = esc
	}

	// Resolve payment mode; default to "transfer" when omitted for backwards-compat.
	paymentMode := req.PaymentMode
	if paymentMode == "" {
		paymentMode = "transfer"
	}

	// Resolve clause flags.
	clauseSet := map[string]bool{}
	for _, c := range req.Clauses {
		clauseSet[c] = true
	}

	// Render a real EPC/Girocode QR into the build dir when the request wants
	// the QR (ShowQR), payment is by bank transfer (a SEPA QR is meaningless
	// for cash), and the profile has the data to build a valid payload. On any
	// failure we leave HasQRFile false so the design falls back to its
	// placeholder rather than failing the build.
	// Resolve the bank account: request override wins, else the profile's
	// own default. Missing/unknown id leaves acct zero-valued, so IBAN/BIC/
	// BankName render empty and the EPC QR is silently skipped below —
	// same graceful-degradation as an empty profile account before this.
	bankAccountID := req.BankAccountID
	if bankAccountID == "" {
		bankAccountID = p.DefaultBankAccountID
	}
	var acct BankAccount
	if a, ok := bankAccounts[bankAccountID]; ok {
		acct = *a
	}

	accountHolder := acct.Holder
	if accountHolder == "" {
		accountHolder = p.SenderName
	}

	// Who signs the letter. The legal issuer (SenderName) is often a company,
	// but a letter is signed by a person — so this is its own field, defaulting
	// to the issuer when the request leaves it empty.
	signatureName := strings.TrimSpace(req.SignatureName)
	if signatureName == "" {
		signatureName = p.SenderName
	}

	hasQRFile := false
	if !req.HideQR && paymentMode == "transfer" {
		if payload := buildEPCPayload(accountHolder, acct.IBAN, acct.BIC, req, formatCents(payableCents)); payload != "" {
			// Error correction level M is mandated by the EPC specification.
			if err := qrcode.WriteFile(payload, qrcode.Medium, 512, filepath.Join(tmpDir, "epc-qr.png")); err != nil {
				log.Printf("EPC QR render failed for %s: %v; falling back to placeholder", req.InvoiceReference, err)
			} else {
				hasQRFile = true
			}
		}
	}

	data := TemplateData{
		TaxID:             latexEscape(p.TaxID),
		TaxOffice:         latexEscape(p.TaxOffice),
		SenderFirm:        latexEscape(p.Name),
		SenderName:        latexEscape(p.SenderName),
		SenderCompany:     strings.Join(companyLines, `\\`),
		SenderStreet:      latexEscape(p.SenderStreet),
		SenderZIP:         latexEscape(p.SenderZIP),
		SenderCity:        latexEscape(p.SenderCity),
		SenderTelephone:   latexEscape(p.SenderTelephone),
		SenderMobilephone: latexEscape(p.SenderMobilephone),
		SenderEmail:       p.SenderEmail,
		SenderWeb:         p.SenderWeb,
		AccountRCPT:       latexEscape(accountHolder),
		AccountIBAN:       latexEscape(acct.IBAN),
		AccountBIC:        latexEscape(acct.BIC),
		AccountBankName:   latexEscape(acct.BankName),
		VatID:             vatID(req, p),
		VatRate:           singleVatRate,
		InvoiceDate:       latexEscape(req.InvoiceDate),
		PayDate:           latexEscape(req.PayDate),
		InvoiceReference:  latexEscape(req.InvoiceReference),
		InvoiceSalutation: latexEscape(req.InvoiceSalutation),
		InvoiceText:       latexEscape(req.InvoiceText),
		InvoiceEnclosures: req.InvoiceEnclosures,
		InvoiceClosing:    latexEscape(req.InvoiceClosing),
		SignatureName:     latexEscape(signatureName),
		CustomerCompany:   latexEscape(req.CustomerCompany),
		CustomerName:      latexEscape(req.CustomerName),
		CustomerStreet:    latexEscape(req.CustomerStreet),
		CustomerZIP:       latexEscape(req.CustomerZIP),
		CustomerCity:      latexEscape(req.CustomerCity),
		CustomerNumber:    latexEscape(req.CustomerNumber),
		ProjectTitle:      latexEscape(req.ProjectTitle),
		ServiceDateNote:   latexEscape(req.ServiceDateNote),
		Items:             escapedItems,

		VatBreakdown:        vatBreakdown,
		NetTotalStr:         formatCents(totalNetCents),
		VatTotalStr:         formatCents(totalVatCents),
		VatTotalCents:       totalVatCents,
		GrossTotalStr:       formatCents(totalGrossCents),
		HasMultipleVatRates: hasMultipleVatRates,
		HasAnyVat:           hasAnyVat,
		HasOffset:           offsetCents > 0,
		OffsetLabel:         latexEscape(req.OffsetLabel),
		OffsetAmountStr:     formatCents(offsetCents),
		PayableTotalStr:     formatCents(payableCents),

		ShortName:    latexEscape(p.ShortName),
		HasLogo:      hasLogo,
		HasSenderWeb: strings.TrimSpace(p.SenderWeb) != "",
		HasTaxOffice: strings.TrimSpace(p.TaxOffice) != "",

		ShowQR:       !req.HideQR,
		HasQRFile:    hasQRFile,
		IsEnglish:    strings.EqualFold(req.Language, "en"),
		CommaDecimal: req.DecimalSeparator != "dot", // default comma (EUR)

		HasProjectTitle: req.ProjectTitle != "",

		HasServiceDateNote: req.ServiceDateNote != "",

		PaymentMode:       paymentMode,
		IsPaymentTransfer: paymentMode == "transfer",
		IsPaymentCashDue:  paymentMode == "cash_due",
		IsPaymentCashPaid: paymentMode == "cash_paid",
		CashPaidDate:      latexEscape(req.CashPaidDate),

		ShowWarrantyExcluded: clauseSet["warranty_excluded"],
		ShowRetentionOfTitle: clauseSet["retention_of_title"],
		ShowLateFeeWarning:   clauseSet["late_fee_warning"],
	}

	if err := renderTemplate(tmpDir, "_data.tex", "templates/_data.tex.tmpl", data); err != nil {
		return "", cleanup, err
	}
	if err := renderTemplate(tmpDir, cfg.itemsOut, cfg.itemsTmpl, data); err != nil {
		return "", cleanup, err
	}
	// Delivery notes get the structured \Fee items too, so a design can lay
	// out its own Lieferschein table (lexware) instead of the fixed snippet.
	if cfg.itemsOut != "_invoice.tex" {
		if err := renderTemplate(tmpDir, "_invoice.tex", "templates/_invoice.tex.tmpl", data); err != nil {
			return "", cleanup, err
		}
	}

	// Run pdflatex twice so cross-references resolve correctly.
	// Only check the exit code on the final run — the first run commonly
	// returns exit 1 due to unresolved cross-references / missing .aux.
	for i := range 2 {
		cmd := exec.Command("pdflatex", "-interaction=nonstopmode", cfg.mainTexName)
		cmd.Dir = tmpDir
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil && i == 1 {
			return "", cleanup, fmt.Errorf("pdflatex failed: %w\n\n%s", err, out.String())
		}
	}

	return filepath.Join(tmpDir, cfg.outputPDF), cleanup, nil
}

func renderTemplate(dir, outName, tmplPath string, data any) error {
	src, err := embedded.ReadFile(tmplPath)
	if err != nil {
		return fmt.Errorf("read template %s: %w", tmplPath, err)
	}
	tmpl, err := template.New(outName).Parse(string(src))
	if err != nil {
		return fmt.Errorf("parse template %s: %w", tmplPath, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return fmt.Errorf("execute template %s: %w", tmplPath, err)
	}
	return os.WriteFile(filepath.Join(dir, outName), buf.Bytes(), 0644)
}

func vatID(req InvoiceRequest, p *Profile) string {
	if !req.UseVat {
		return ""
	}
	return p.VatID
}

// buildEPCPayload assembles the EPC069-12 ("Girocode") version 002 payload for
// a SEPA Credit Transfer (SCT) from raw, un-escaped profile/request data. The
// returned string is encoded verbatim into the QR image; banking apps parse it
// to pre-fill a transfer. Fields are LF-separated; trailing empty fields are
// dropped. Returns "" (caller skips the QR) when IBAN or amount is missing.
//
// Field order (EPC069-12 §2.2): ServiceTag, Version, Charset, Identification,
// BIC, Name, IBAN, Amount, PurposeCode, StructuredRef, UnstructuredRemittance.
// We use the unstructured remittance (field 11) and leave the structured
// reference (field 10) empty, as the two are mutually exclusive.
func buildEPCPayload(senderName, accountIBAN, accountBIC string, req InvoiceRequest, grossTotalStr string) string {
	iban := strings.ReplaceAll(accountIBAN, " ", "")
	if iban == "" || grossTotalStr == "" || grossTotalStr == "0.00" {
		return ""
	}

	name := truncateRunes(strings.TrimSpace(senderName), 70)
	remittance := strings.TrimSpace("Rechnung " + req.InvoiceReference + " " + senderName)
	remittance = truncateRunes(remittance, 140)

	fields := []string{
		"BCD",                         // Service Tag
		"002",                         // Version
		"1",                           // Character set: 1 = UTF-8
		"SCT",                         // Identification: SEPA Credit Transfer
		strings.TrimSpace(accountBIC), // BIC (optional within SEPA)
		name,                          // Beneficiary name (≤70)
		iban,                          // IBAN, no spaces
		"EUR" + grossTotalStr,         // Amount, e.g. EUR398.50
		"",                            // Purpose code (unused)
		"",                            // Structured reference (unused)
		remittance,                    // Unstructured remittance (≤140)
	}

	// Drop trailing empty fields per spec to keep the payload compact.
	end := len(fields)
	for end > 0 && fields[end-1] == "" {
		end--
	}
	return strings.Join(fields[:end], "\n")
}

// truncateRunes shortens s to at most n runes (not bytes), keeping multibyte
// characters intact.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// itemDescription returns the LaTeX-escaped item description, with the VAT
// rate appended (e.g. "Cappuccino (19\% MwSt.)") only when showVatLabel is set
// (i.e. the invoice mixes rates, so per-line rates aid clarity). An optional
// free-text Note is appended as \FeeNote{…}, which each design renders as a
// styled sub-line inside the same description cell.
func itemDescription(item LineItem, showVatLabel bool) string {
	desc := latexEscape(item.Description)
	if showVatLabel && item.VatRate != "" {
		desc += ` (` + item.VatRate + `\% MwSt.)`
	}
	// Each line of the note becomes its own sub-line (\FeeBreak, defined
	// protected in _data.tex so the designs' \edef row builders keep it);
	// runs of spaces inside a line collapse.
	var lines []string
	for _, l := range strings.Split(item.Note, "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			lines = append(lines, latexEscape(l))
		}
	}
	if len(lines) > 0 {
		desc += `\FeeNote{` + strings.Join(lines, `\FeeBreak `) + `}`
	}
	return desc
}

// latexEscape escapes characters that are special in LaTeX text mode.
// It intentionally does not escape backslash, braces, tilde, or caret
// so users can include basic LaTeX in text fields if needed.
// SenderEmail and SenderWeb are intentionally not passed through this
// function — they are used inside \href / \url which handle their own escaping.
func latexEscape(s string) string {
	s = strings.ReplaceAll(s, `&`, `\&`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `$`, `\$`)
	s = strings.ReplaceAll(s, `#`, `\#`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	// `"` is not special in plain LaTeX, but every design loads babel with
	// ngerman, which makes it an ACTIVE character heading the `"a` → ä
	// shorthand family. An unescaped `"` therefore never reaches the
	// typesetter as a character: it starts a shorthand that runs past the
	// closing brace of the surrounding macro argument and aborts the build
	// with `Argument of \language@active@arg" has an extra }`. Users who
	// want typographic German quotes can type „ and “ directly; those are
	// plain UTF-8 and pass through untouched.
	s = strings.ReplaceAll(s, `"`, `\textquotedbl{}`)
	return s
}
