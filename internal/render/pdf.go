package render

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kidthales/resumai/internal/domain"
)

var (
	// ErrChromiumNotFound is returned when neither Chrome nor Edge can be located on the host.
	ErrChromiumNotFound = errors.New("headless chromium binary (Chrome or Edge) not found on host")

	// ErrCDPTimeout is returned when a CDP operation times out.
	ErrCDPTimeout = errors.New("chrome devtools protocol operation timed out")
)

// LayoutTelemetry stores optical layout, pagination, and typography measurements
// extracted directly from the headless Chromium DOM via Range.getClientRects().
type LayoutTelemetry struct {
	PageCount          int               `json:"page_count"`
	LastPageFillRatio  float64           `json:"last_page_fill_ratio"`
	OverflowPX         float64           `json:"overflow_px"`
	ContentHeightPX    float64           `json:"content_height_px"`
	PageHeightPX       float64           `json:"page_height_px"`
	UsablePageHeightPX float64           `json:"usable_page_height_px"`
	Bullets            []BulletTelemetry `json:"bullets,omitempty"`
	OrphanBullets      []OrphanBullet    `json:"orphan_bullets,omitempty"`
}

// BulletTelemetry holds physical rendering measurements for an individual accomplishment bullet.
type BulletTelemetry struct {
	ID            string  `json:"id"`
	Text          string  `json:"text"`
	LineCount     int     `json:"line_count"`
	LastLineWidth float64 `json:"last_line_width"`
	LineWidth     float64 `json:"line_width"`
	LastLineRatio float64 `json:"last_line_ratio"`
	StartTop      float64 `json:"start_top"`
	EndBottom     float64 `json:"end_bottom"`
	StartPage     int     `json:"start_page"`
	EndPage       int     `json:"end_page"`
	IsOrphan      bool    `json:"is_orphan"`
	OrphanReason  string  `json:"orphan_reason,omitempty"`
}

// OrphanBullet identifies a bullet point suffering from typographic runts or split page boundaries.
type OrphanBullet struct {
	ID            string  `json:"id"`
	Text          string  `json:"text"`
	LineCount     int     `json:"line_count"`
	LastLineWidth float64 `json:"last_line_width"`
	LastLineRatio float64 `json:"last_line_ratio"`
	Reason        string  `json:"reason"`
}

// PDFPrinter manages headless host Chromium processes (Chrome/Edge) to render
// pixel-perfect PDFs via Page.printToPDF and extract DOM layout telemetry.
type PDFPrinter struct {
	chromiumPath string
	htmlRenderer *HTMLRenderer
	theme        *ThemeManifest
	targetPages  int
	timeout      time.Duration
}

// PDFPrinterOption configures a PDFPrinter instance.
type PDFPrinterOption func(*PDFPrinter)

// WithChromiumPath sets an explicit path to the Chrome/Edge binary.
func WithChromiumPath(path string) PDFPrinterOption {
	return func(p *PDFPrinter) {
		p.chromiumPath = path
	}
}

// WithHTMLRenderer configures an existing HTMLRenderer instance.
func WithHTMLRenderer(r *HTMLRenderer) PDFPrinterOption {
	return func(p *PDFPrinter) {
		p.htmlRenderer = r
	}
}

// WithTheme configures a ThemeManifest for the printer's HTMLRenderer.
func WithTheme(t *ThemeManifest) PDFPrinterOption {
	return func(p *PDFPrinter) {
		p.theme = t
	}
}

// WithTargetPages configures the target page budget for overflow calculations.
func WithTargetPages(pages int) PDFPrinterOption {
	return func(p *PDFPrinter) {
		if pages > 0 {
			p.targetPages = pages
		}
	}
}

// WithTimeout configures the execution deadline for headless browser operations.
func WithTimeout(d time.Duration) PDFPrinterOption {
	return func(p *PDFPrinter) {
		if d > 0 {
			p.timeout = d
		}
	}
}

// NewPDFPrinter initializes a headless Chrome/Edge PDF printer and telemetry extractor.
func NewPDFPrinter(opts ...PDFPrinterOption) (*PDFPrinter, error) {
	p := &PDFPrinter{
		targetPages: 1,
		timeout:     30 * time.Second,
	}

	for _, opt := range opts {
		opt(p)
	}

	if p.chromiumPath == "" {
		bin, err := FindChromiumBinary()
		if err != nil {
			return nil, err
		}
		p.chromiumPath = bin
	}

	if p.htmlRenderer == nil {
		hr, err := NewHTMLRenderer(p.theme)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize HTMLRenderer for PDFPrinter: %w", err)
		}
		p.htmlRenderer = hr
	}

	return p, nil
}

// ChromiumPath returns the resolved path to the Chromium executable.
func (p *PDFPrinter) ChromiumPath() string {
	return p.chromiumPath
}

// Print renders a ResumeDocument into PDF bytes and extracts DOM layout telemetry.
// PII is injected strictly into an isolated document clone at render time to enforce the air-gap invariant.
func (p *PDFPrinter) Print(doc *ResumeDocument, pii *domain.PIIHeader) ([]byte, *LayoutTelemetry, error) {
	if doc == nil {
		return nil, nil, errors.New("cannot print nil ResumeDocument")
	}

	targetPages := p.targetPages
	if doc.Metadata.PageBudget > 0 {
		targetPages = doc.Metadata.PageBudget
	}

	htmlBytes, err := p.htmlRenderer.Render(doc, pii)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to render HTML for PDF print: %w", err)
	}

	return p.executeCDP(htmlBytes, targetPages, true)
}

// Render implements the standard rendering interface, returning PDF bytes.
func (p *PDFPrinter) Render(doc *ResumeDocument, pii *domain.PIIHeader) ([]byte, error) {
	pdf, _, err := p.Print(doc, pii)
	return pdf, err
}

// PrintHTML renders arbitrary HTML bytes to PDF and extracts DOM layout telemetry.
func (p *PDFPrinter) PrintHTML(htmlBytes []byte) ([]byte, *LayoutTelemetry, error) {
	return p.executeCDP(htmlBytes, p.targetPages, true)
}

// ExtractTelemetry extracts DOM layout metrics from HTML bytes without generating PDF bytes.
func (p *PDFPrinter) ExtractTelemetry(htmlBytes []byte) (*LayoutTelemetry, error) {
	_, telemetry, err := p.executeCDP(htmlBytes, p.targetPages, false)
	return telemetry, err
}

// ExtractDocumentTelemetry renders the ResumeDocument to HTML and measures DOM layout metrics.
func (p *PDFPrinter) ExtractDocumentTelemetry(doc *ResumeDocument, pii *domain.PIIHeader) (*LayoutTelemetry, error) {
	if doc == nil {
		return nil, errors.New("cannot extract telemetry from nil ResumeDocument")
	}

	targetPages := p.targetPages
	if doc.Metadata.PageBudget > 0 {
		targetPages = doc.Metadata.PageBudget
	}

	htmlBytes, err := p.htmlRenderer.Render(doc, pii)
	if err != nil {
		return nil, fmt.Errorf("failed to render HTML for telemetry: %w", err)
	}

	_, telemetry, err := p.executeCDP(htmlBytes, targetPages, false)
	return telemetry, err
}

// executeCDP launches headless Chromium, navigates to the rendered HTML, evaluates DOM telemetry,
// and conditionally generates PDF bytes via Page.printToPDF.
func (p *PDFPrinter) executeCDP(htmlBytes []byte, targetPages int, generatePDF bool) ([]byte, *LayoutTelemetry, error) {
	if len(htmlBytes) == 0 {
		return nil, nil, errors.New("cannot execute CDP on empty HTML payload")
	}

	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()

	// 1. Write HTML to temporary file
	tmpHTML, err := os.CreateTemp("", "resumai-render-*.html")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create temporary HTML file: %w", err)
	}
	tmpHTMLPath := tmpHTML.Name()
	defer os.Remove(tmpHTMLPath)

	if _, err := tmpHTML.Write(htmlBytes); err != nil {
		tmpHTML.Close()
		return nil, nil, fmt.Errorf("failed to write temporary HTML content: %w", err)
	}
	if err := tmpHTML.Close(); err != nil {
		return nil, nil, fmt.Errorf("failed to close temporary HTML file: %w", err)
	}

	// 2. Create isolated temporary Chromium user data directory
	tmpUserDataDir, err := os.MkdirTemp("", "resumai-chromium-*")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create chromium user data dir: %w", err)
	}
	defer os.RemoveAll(tmpUserDataDir)

	// 3. Launch host Chromium with modern headless mode
	args := chromiumLaunchArgs(tmpUserDataDir)

	cmd := exec.CommandContext(ctx, p.chromiumPath, args...)
	if runtime.GOOS == "linux" {
		cmd.Env = append(os.Environ(), "DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null")
	}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to attach chromium stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("failed to start headless chromium: %w", err)
	}

	// Ensure process termination on exit
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	// 4. Read DevTools listening port/URL from stderr using configured printer timeout
	portTimeout := p.timeout
	if portTimeout <= 0 {
		portTimeout = 30 * time.Second
	}
	port, err := extractDevToolsPort(stderrPipe, portTimeout)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse devtools port from chromium: %w", err)
	}

	// 5. Query /json/list to find the target page WebSocket URL
	pageWSURL, err := getPageWebSocketURL(ctx, port)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to obtain page websocket debugger url: %w", err)
	}

	// 6. Connect minimal RFC 6455 WebSocket client
	ws, err := dialCDPWebSocket(ctx, pageWSURL)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect CDP websocket: %w", err)
	}
	defer ws.Close()

	// 7. Initialize CDP domains and lock screen viewport to printable content width
	if _, err := ws.Call(ctx, "Page.enable", nil); err != nil {
		return nil, nil, fmt.Errorf("CDP Page.enable failed: %w", err)
	}
	if _, err := ws.Call(ctx, "Runtime.enable", nil); err != nil {
		return nil, nil, fmt.Errorf("CDP Runtime.enable failed: %w", err)
	}

	var pageCfg PageConfig
	if p.htmlRenderer != nil && p.htmlRenderer.Theme() != nil {
		pageCfg = p.htmlRenderer.Theme().Page
	} else if p.theme != nil {
		pageCfg = p.theme.Page
	}

	viewportWidth, viewportHeight := pageViewportPX(pageCfg)
	emulationParams := map[string]interface{}{
		"width":             viewportWidth,
		"height":            viewportHeight,
		"deviceScaleFactor": 1,
		"mobile":            false,
	}
	if _, err := ws.Call(ctx, "Emulation.setDeviceMetricsOverride", emulationParams); err != nil {
		return nil, nil, fmt.Errorf("CDP Emulation.setDeviceMetricsOverride failed: %w", err)
	}
	_, _ = ws.Call(ctx, "Emulation.setScrollbarsHidden", map[string]interface{}{"hidden": true})

	// 8. Subscribe to Page.loadEventFired before navigating so the load signal cannot be missed.
	loadCh, unsubLoad := ws.Subscribe("Page.loadEventFired")
	defer unsubLoad()

	// Navigate to the temporary HTML file via canonical file:/// URI
	fileURI := filePathToURI(tmpHTMLPath)
	navParams := map[string]interface{}{
		"url": fileURI,
	}
	navRaw, err := ws.Call(ctx, "Page.navigate", navParams)
	if err != nil {
		return nil, nil, fmt.Errorf("CDP Page.navigate failed: %w", err)
	}
	var navResp struct {
		ErrorText string `json:"errorText"`
	}
	if len(navRaw) > 0 && json.Unmarshal(navRaw, &navResp) == nil && navResp.ErrorText != "" {
		return nil, nil, fmt.Errorf("CDP Page.navigate error: %s", navResp.ErrorText)
	}

	select {
	case <-loadCh:
	case <-ctx.Done():
		return nil, nil, fmt.Errorf("CDP Page.loadEventFired wait failed: %w", ctx.Err())
	case <-ws.closed:
		return nil, nil, errors.New("CDP websocket closed while waiting for Page.loadEventFired")
	}

	// 9. Await committed file:// DOM load and embedded offline fonts readiness
	if err := awaitDocumentAndFonts(ctx, ws, loadCh); err != nil {
		return nil, nil, fmt.Errorf("CDP font wait evaluation failed: %w", err)
	}

	// 10. Extract DOM Layout Telemetry using Range.getClientRects()
	telemetryScript := buildTelemetryScript(targetPages, pageCfg)
	evalParams := map[string]interface{}{
		"expression":    telemetryScript,
		"awaitPromise":  true,
		"returnByValue": true,
	}

	telemetryRaw, err := evaluateCDPWithRetry(ctx, ws, evalParams, loadCh)
	if err != nil {
		return nil, nil, fmt.Errorf("CDP layout telemetry evaluation failed: %w", err)
	}

	var evalResp struct {
		Result struct {
			Value LayoutTelemetry `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(telemetryRaw, &evalResp); err != nil {
		return nil, nil, fmt.Errorf("failed to parse layout telemetry JSON: %w", err)
	}
	telemetry := evalResp.Result.Value

	// 11. Optionally generate PDF via Page.printToPDF
	var pdfBytes []byte
	if generatePDF {
		if _, err := ws.Call(ctx, "Emulation.clearDeviceMetricsOverride", nil); err != nil {
			return nil, nil, fmt.Errorf("CDP Emulation.clearDeviceMetricsOverride failed: %w", err)
		}
		_, _ = ws.Call(ctx, "Emulation.setScrollbarsHidden", map[string]interface{}{"hidden": false})

		paperWidth, paperHeight, marginTop, marginBottom, marginLeft, marginRight := pageGeometryInches(pageCfg)
		printParams := map[string]interface{}{
			"printBackground":   true,
			"preferCSSPageSize": true,
			"paperWidth":        paperWidth,
			"paperHeight":       paperHeight,
			"marginTop":         marginTop,
			"marginBottom":      marginBottom,
			"marginLeft":        marginLeft,
			"marginRight":       marginRight,
			"generateTaggedPDF": true,
		}

		pdfRaw, err := ws.Call(ctx, "Page.printToPDF", printParams)
		if err != nil {
			return nil, nil, fmt.Errorf("CDP Page.printToPDF failed: %w", err)
		}

		var pdfResp struct {
			Data string `json:"data"`
		}
		if err := json.Unmarshal(pdfRaw, &pdfResp); err != nil {
			return nil, nil, fmt.Errorf("failed to unmarshal printToPDF response: %w", err)
		}

		decoded, err := base64.StdEncoding.DecodeString(pdfResp.Data)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to decode base64 PDF bytes: %w", err)
		}
		pdfBytes = decoded
	}

	return pdfBytes, &telemetry, nil
}

// parseDimensionToInchesBase converts CSS dimension strings to inches, rejecting non-finite,
// negative, or overflowed values and returning (0, false) when parsing fails.
func parseDimensionToInchesBase(dim string) (float64, bool) {
	dim = strings.TrimSpace(strings.ToLower(dim))
	if dim == "" {
		return 0, false
	}
	if dim == "0" {
		return 0.0, true
	}

	unitScales := []struct {
		suffix string
		scale  float64
	}{
		{"in", 1.0},
		{"pt", 1.0 / 72.0},
		{"mm", 1.0 / mmPerInch},
		{"cm", 1.0 / cmPerInch},
		{"px", 1.0 / DefaultDPI},
	}

	for _, u := range unitScales {
		if strings.HasSuffix(dim, u.suffix) {
			v, err := strconv.ParseFloat(strings.TrimSuffix(dim, u.suffix), 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return 0, false
			}
			inches := v * u.scale
			if math.IsNaN(inches) || math.IsInf(inches, 0) || math.IsInf(inches*DefaultDPI, 0) {
				return 0, false
			}
			return inches, true
		}
	}
	return 0, false
}

// parseDimensionToPX converts CSS dimension strings to pixels at 96 DPI.
func parseDimensionToPX(dim string, defaultPX float64) float64 {
	inches, ok := parseDimensionToInchesBase(dim)
	if !ok {
		return defaultPX
	}
	px := inches * DefaultDPI
	if math.IsNaN(px) || math.IsInf(px, 0) {
		return defaultPX
	}
	return px
}

// parseDimensionToInches converts CSS dimension strings to inches.
func parseDimensionToInches(dim string, defaultInches float64) float64 {
	inches, ok := parseDimensionToInchesBase(dim)
	if !ok {
		return defaultInches
	}
	return inches
}

const (
	// DefaultDPI is the standard screen and CSS rendering pixel density.
	DefaultDPI = 96.0
	// DefaultMarginInches is the fallback page margin (0.5 inches = 48 CSS pixels).
	DefaultMarginInches = 0.5
	// DefaultMarginPX is the vertical margin per edge at 96 DPI (0.5in * 96 DPI = 48.0px).
	DefaultMarginPX = DefaultMarginInches * DefaultDPI
	// DefaultMarginYPX is the combined top and bottom vertical margin offset at 96 DPI (96.0px).
	DefaultMarginYPX = DefaultMarginPX * 2.0

	letterWidthInches  = 8.5
	letterHeightInches = 11.0
	a4WidthMM          = 210.0
	a4HeightMM         = 297.0
	mmPerInch          = 25.4
	cmPerInch          = 2.54
)

// pageGeometryPX computes physical page height and vertical margins in pixels at 96 DPI.
func pageGeometryPX(page PageConfig) (pageHeight, marginY float64) {
	pageHeight = letterHeightInches * DefaultDPI // US Letter default at 96 DPI: 11in = 1056px
	if strings.EqualFold(strings.TrimSpace(page.Size), "a4") {
		pageHeight = a4HeightMM * DefaultDPI / mmPerInch // A4 height: 297mm ≈ 1122.52px
	}

	topPX := parseDimensionToPX(page.MarginTop, DefaultMarginPX)    // default 0.5in = 48px
	botPX := parseDimensionToPX(page.MarginBottom, DefaultMarginPX) // default 0.5in = 48px
	marginY = topPX + botPX
	if math.IsNaN(marginY) || math.IsInf(marginY, 0) || marginY < 0 {
		marginY = DefaultMarginYPX
	}
	return pageHeight, marginY
}

// pageContentWidthPX computes the printable content width (pageWidth - marginLeft - marginRight)
// in CSS pixels at 96 DPI across US Letter and A4 page configurations.
func pageContentWidthPX(page PageConfig) float64 {
	pageWidth := letterWidthInches * DefaultDPI // US Letter default at 96 DPI: 8.5in = 816px
	if strings.EqualFold(strings.TrimSpace(page.Size), "a4") {
		pageWidth = a4WidthMM * DefaultDPI / mmPerInch // A4 width: 210mm ≈ 793.70px
	}

	leftPX := parseDimensionToPX(page.MarginLeft, DefaultMarginPX)
	rightPX := parseDimensionToPX(page.MarginRight, DefaultMarginPX)
	contentWidth := pageWidth - leftPX - rightPX
	if math.IsNaN(contentWidth) || math.IsInf(contentWidth, 0) || contentWidth < 1.0 {
		return 1.0
	}
	return contentWidth
}

// pageViewportPX computes integer CSS viewport dimensions (width, height) in pixels at 96 DPI
// matching the printable content box (pageWidth - marginLeft - marginRight by usableHeight).
func pageViewportPX(page PageConfig) (width, height int) {
	contentWidth := pageContentWidthPX(page)
	pageHeight, marginY := pageGeometryPX(page)
	usableHeight := pageHeight - marginY
	if math.IsNaN(usableHeight) || math.IsInf(usableHeight, 0) || usableHeight < 1.0 {
		usableHeight = pageHeight
	}

	width = int(math.Ceil(contentWidth))
	height = int(math.Ceil(usableHeight))
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	return width, height
}

// pageGeometryInches computes physical paper dimensions and margins in inches for CDP printToPDF.
func pageGeometryInches(page PageConfig) (width, height, top, bottom, left, right float64) {
	width = letterWidthInches   // default US Letter width in inches
	height = letterHeightInches // default US Letter height in inches
	if strings.EqualFold(strings.TrimSpace(page.Size), "a4") {
		width = a4WidthMM / mmPerInch   // A4 width: 210mm ≈ 8.27in
		height = a4HeightMM / mmPerInch // A4 height: 297mm ≈ 11.69in
	}

	top = parseDimensionToInches(page.MarginTop, DefaultMarginInches)
	bottom = parseDimensionToInches(page.MarginBottom, DefaultMarginInches)
	left = parseDimensionToInches(page.MarginLeft, DefaultMarginInches)
	right = parseDimensionToInches(page.MarginRight, DefaultMarginInches)
	return width, height, top, bottom, left, right
}

// buildTelemetryScript compiles the in-browser JavaScript evaluation payload.
func buildTelemetryScript(targetPages int, page PageConfig) string {
	if targetPages <= 0 {
		targetPages = 1
	}

	pageHeight, marginY := pageGeometryPX(page)

	return fmt.Sprintf(`(() => {
		const resumePage = document.querySelector('.resume-page') || document.body;
		const rect = resumePage.getBoundingClientRect();
		const contentHeight = Math.max(resumePage.scrollHeight || 0, rect.height || 0);

		const pageHeight = %.2f;
		const marginY = %.2f;
		const rawUsableHeight = pageHeight - marginY;
		const usableHeight = (Number.isFinite(rawUsableHeight) && rawUsableHeight >= 1.0) ? rawUsableHeight : pageHeight;

		const targetPages = %d;
		const allowedHeight = targetPages * usableHeight;
		const overflowPX = Math.max(0, contentHeight - allowedHeight);

		const pageCount = Math.max(1, Math.ceil(contentHeight / usableHeight));

		let lastPageFillRatio = 0.0;
		if (contentHeight > 0) {
			const remainder = contentHeight %% usableHeight;
			const lastPageContent = (remainder === 0 && contentHeight >= usableHeight) ? usableHeight : remainder;
			lastPageFillRatio = lastPageContent / usableHeight;
		}

		const bullets = [];
		const orphanBullets = [];
		const bulletEls = document.querySelectorAll('.resume-bullet');

		bulletEls.forEach((el) => {
			const id = el.getAttribute('data-bullet-id') || '';
			const text = (el.textContent || '').trim();

			let lineCount = 1;
			let lastLineWidth = 0.0;
			let maxLineWidth = 0.0;
			let startTop = 0.0;
			let endBottom = 0.0;

			// Range.getClientRects() emits one DOMRect per inline box (e.g., <strong>, <a>, <em>).
			// Group non-empty fragments into visual lines by top coordinate (<= 1px tolerance)
			// so multi-span lines report true visual line count and horizontal span (maxRight - minLeft).
			const range = document.createRange();
			range.selectNodeContents(el);
			const rawRects = range.getClientRects();

			const lines = [];
			if (rawRects && rawRects.length > 0) {
				for (let i = 0; i < rawRects.length; i++) {
					const r = rawRects[i];
					if (!r || r.width <= 0 || r.height <= 0) {
						continue;
					}
					const rMid = (r.top + r.bottom) * 0.5;
					let matched = null;
					for (let j = 0; j < lines.length; j++) {
						const lineMid = (lines[j].minTop + lines[j].maxBottom) * 0.5;
						const lineH = Math.max(1.0, lines[j].maxBottom - lines[j].minTop);
						if (Math.abs(r.top - lines[j].anchorTop) <= 1.0 || Math.abs(rMid - lineMid) <= Math.min(r.height, lineH) * 0.5) {
							matched = lines[j];
							break;
						}
					}
					if (matched) {
						if (r.top < matched.minTop) matched.minTop = r.top;
						if (r.bottom > matched.maxBottom) matched.maxBottom = r.bottom;
						if (r.left < matched.minLeft) matched.minLeft = r.left;
						if (r.right > matched.maxRight) matched.maxRight = r.right;
					} else {
						lines.push({
							anchorTop: r.top,
							minTop: r.top,
							maxBottom: r.bottom,
							minLeft: r.left,
							maxRight: r.right
						});
					}
				}
			}

			if (lines.length > 0) {
				lines.sort((a, b) => a.minTop - b.minTop);
				lineCount = lines.length;
				startTop = lines[0].minTop;
				endBottom = lines[lines.length - 1].maxBottom;
				for (let i = 0; i < lines.length; i++) {
					const w = Math.max(0, lines[i].maxRight - lines[i].minLeft);
					if (w > maxLineWidth) {
						maxLineWidth = w;
					}
					if (i === lines.length - 1) {
						lastLineWidth = w;
					}
				}
			} else {
				const bRect = el.getBoundingClientRect();
				startTop = bRect.top;
				endBottom = bRect.bottom;
				lastLineWidth = bRect.width;
				maxLineWidth = bRect.width;
			}

			const lastLineRatio = maxLineWidth > 0 ? (lastLineWidth / maxLineWidth) : 1.0;
			const startPage = Math.floor(Math.max(0, startTop) / usableHeight) + 1;
			const endPage = Math.floor(Math.max(0, endBottom) / usableHeight) + 1;

			let isOrphan = false;
			let reason = '';

			if (endPage > startPage) {
				isOrphan = true;
				reason = 'split_page_boundary';
			} else if (lineCount > 1 && (lastLineRatio < 0.20 || lastLineWidth < 75.0)) {
				isOrphan = true;
				reason = 'typographic_runt';
			}

			const bTelemetry = {
				id: id,
				text: text,
				line_count: lineCount,
				last_line_width: Math.round(lastLineWidth * 100) / 100,
				line_width: Math.round(maxLineWidth * 100) / 100,
				last_line_ratio: Math.round(lastLineRatio * 1000) / 1000,
				start_top: Math.round(startTop * 100) / 100,
				end_bottom: Math.round(endBottom * 100) / 100,
				start_page: startPage,
				end_page: endPage,
				is_orphan: isOrphan,
				orphan_reason: reason
			};
			bullets.push(bTelemetry);

			if (isOrphan) {
				orphanBullets.push({
					id: id,
					text: text,
					line_count: lineCount,
					last_line_width: bTelemetry.last_line_width,
					last_line_ratio: bTelemetry.last_line_ratio,
					reason: reason
				});
			}
		});

		return {
			page_count: pageCount,
			last_page_fill_ratio: Math.round(lastPageFillRatio * 1000) / 1000,
			overflow_px: Math.round(overflowPX * 100) / 100,
			content_height_px: Math.round(contentHeight * 100) / 100,
			page_height_px: pageHeight,
			usable_page_height_px: usableHeight,
			bullets: bullets,
			orphan_bullets: orphanBullets
		};
	})()`, pageHeight, marginY, targetPages)
}

// CalculateLayoutTelemetry provides a pure calculation model for layout metrics
// from raw geometric inputs, enabling headless/mock validation without browser execution.
// Paper geometry and margins are derived from the optional PageConfig. When no PageConfig is passed,
// standard US Letter geometry (1056px height) and DefaultMarginYPX (96.0px vertical margins, 0.5in top + 0.5in bottom at 96 DPI)
// are applied as canonical defaults.
func CalculateLayoutTelemetry(contentHeight, usableHeight float64, targetPages int, bullets []BulletTelemetry, page ...PageConfig) LayoutTelemetry {
	var cfg PageConfig
	if len(page) > 0 {
		cfg = page[0]
	}
	pageHeight, marginY := pageGeometryPX(cfg)

	if usableHeight <= 0 {
		usableHeight = pageHeight - marginY
	}
	if math.IsNaN(usableHeight) || math.IsInf(usableHeight, 0) || usableHeight < 1.0 {
		usableHeight = pageHeight
	}
	if targetPages <= 0 {
		targetPages = 1
	}

	allowedHeight := float64(targetPages) * usableHeight
	overflow := 0.0
	if contentHeight > allowedHeight {
		overflow = contentHeight - allowedHeight
	}

	pageCount := 1
	if contentHeight > 0 {
		pageCount = int((contentHeight + usableHeight - 1e-6) / usableHeight)
		if pageCount < 1 {
			pageCount = 1
		}
	}

	lastPageFill := 0.0
	if contentHeight > 0 {
		usableCents := int(usableHeight * 100)
		rem := 0.0
		if usableCents > 0 {
			rem = float64(int(contentHeight*100)%usableCents) / 100.0
		}
		if rem == 0 && contentHeight >= usableHeight {
			lastPageFill = 1.0
		} else {
			lastPageFill = rem / usableHeight
		}
	}

	var orphanBullets []OrphanBullet
	for _, b := range bullets {
		if b.IsOrphan {
			orphanBullets = append(orphanBullets, OrphanBullet{
				ID:            b.ID,
				Text:          b.Text,
				LineCount:     b.LineCount,
				LastLineWidth: b.LastLineWidth,
				LastLineRatio: b.LastLineRatio,
				Reason:        b.OrphanReason,
			})
		}
	}

	return LayoutTelemetry{
		PageCount:          pageCount,
		LastPageFillRatio:  float64(int(lastPageFill*1000)) / 1000.0,
		OverflowPX:         float64(int(overflow*100)) / 100.0,
		ContentHeightPX:    contentHeight,
		PageHeightPX:       pageHeight,
		UsablePageHeightPX: usableHeight,
		Bullets:            bullets,
		OrphanBullets:      orphanBullets,
	}
}

// FindChromiumBinary discovers Google Chrome or Microsoft Edge on the host operating system.
func FindChromiumBinary() (string, error) {
	// 1. Explicit environment variable overrides
	if env := os.Getenv("RESUMAI_CHROME_BIN"); env != "" {
		if fileExists(env) {
			return env, nil
		}
	}
	if env := os.Getenv("CHROME_BIN"); env != "" {
		if fileExists(env) {
			return env, nil
		}
	}

	// 2. Platform-specific known candidate paths
	switch runtime.GOOS {
	case "windows":
		localAppData := os.Getenv("LocalAppData")
		candidates := []string{
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
			filepath.Join(localAppData, `Google\Chrome\Application\chrome.exe`),
			`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
			`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
			filepath.Join(localAppData, `Microsoft\Edge\Application\msedge.exe`),
		}
		for _, c := range candidates {
			if fileExists(c) {
				return c, nil
			}
		}

	case "darwin":
		candidates := []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
		for _, c := range candidates {
			if fileExists(c) {
				return c, nil
			}
		}

	case "linux":
		names := []string{
			"google-chrome",
			"google-chrome-stable",
			"chromium",
			"chromium-browser",
			"microsoft-edge-stable",
			"msedge",
		}
		for _, name := range names {
			if path, err := exec.LookPath(name); err == nil {
				return path, nil
			}
		}
	}

	// 3. General PATH lookup fallback
	fallbacks := []string{"chrome", "google-chrome", "chromium", "msedge", "edge"}
	for _, f := range fallbacks {
		if path, err := exec.LookPath(f); err == nil {
			return path, nil
		}
	}

	return "", ErrChromiumNotFound
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func isTruthyEnv(key string) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	return v != "" && v != "0" && v != "false" && v != "no"
}

var chromiumSandboxDisableEnvVars = []string{
	"RESUMAI_CHROMIUM_NO_SANDBOX",
	"CI",
	"GITHUB_ACTIONS",
}

func hasDockerEnvFile() bool {
	_, err := os.Stat("/.dockerenv")
	return err == nil
}

// shouldDisableChromiumSandboxWithWriter reports whether Chromium renderer sandboxing should be
// disabled, such as inside containers, CI runners, when running as root, or when explicitly opted
// out via RESUMAI_CHROMIUM_NO_SANDBOX=1. Desktop hosts (including desktop Linux) keep the native
// sandbox enabled. When environment overrides disable the sandbox on non-Linux hosts, a diagnostic
// warning is written to warn if non-nil.
func shouldDisableChromiumSandboxWithWriter(goos string, euid int, hasDockerEnv bool, warn io.Writer) bool {
	var envReasons []string
	for _, key := range chromiumSandboxDisableEnvVars {
		if isTruthyEnv(key) {
			envReasons = append(envReasons, key)
		}
	}
	if len(envReasons) > 0 {
		normalizedGOOS := strings.ToLower(strings.TrimSpace(goos))
		if normalizedGOOS != "" && normalizedGOOS != "linux" && warn != nil {
			_, _ = fmt.Fprintf(
				warn,
				"resumai warning: disabling Chromium renderer sandbox on non-Linux host (%s) due to %s\n",
				normalizedGOOS,
				strings.Join(envReasons, ", "),
			)
		}
		return true
	}
	if hasDockerEnv {
		return true
	}
	if euid == 0 {
		return true
	}
	return false
}

var chromiumSandboxWarnOnce = new(sync.Once)

type onceWriter struct {
	once *sync.Once
	w    io.Writer
}

func (o *onceWriter) Write(p []byte) (int, error) {
	if o == nil || o.w == nil {
		return len(p), nil
	}
	if o.once == nil {
		return o.w.Write(p)
	}
	var (
		n   int
		err error
	)
	o.once.Do(func() {
		n, err = o.w.Write(p)
	})
	if err != nil {
		return n, err
	}
	return len(p), nil
}

// chromiumLaunchArgs builds the headless Chromium CLI invocation arguments,
// keeping the native renderer sandbox active on desktop hosts (Windows, macOS, and desktop Linux)
// while passing necessary container/CI sandbox and shared-memory flags when sandboxing is disabled.
// Non-Linux sandbox-disablement warnings are emitted to os.Stderr at most once per process.
func chromiumLaunchArgs(userDataDir string) []string {
	return chromiumLaunchArgsWithOnce(userDataDir, runtime.GOOS, os.Geteuid(), hasDockerEnvFile(), chromiumSandboxWarnOnce, os.Stderr)
}

func chromiumLaunchArgsWithOnce(userDataDir, goos string, euid int, hasDockerEnv bool, warnOnce *sync.Once, warn io.Writer) []string {
	w := warn
	if warnOnce != nil && warn != nil {
		w = &onceWriter{once: warnOnce, w: warn}
	}
	return chromiumLaunchArgsWithWriter(userDataDir, goos, euid, hasDockerEnv, w)
}

func chromiumLaunchArgsWithWriter(userDataDir, goos string, euid int, hasDockerEnv bool, warn io.Writer) []string {
	return chromiumLaunchArgsFor(userDataDir, goos, shouldDisableChromiumSandboxWithWriter(goos, euid, hasDockerEnv, warn))
}

func chromiumLaunchArgsFor(userDataDir, goos string, disableSandbox bool) []string {
	args := []string{
		"--headless=new",
		"--remote-debugging-port=0",
		"--disable-gpu",
		"--disable-software-rasterizer",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-extensions",
		"--disable-sync",
		"--disable-translate",
		"--metrics-recording-only",
		"--mute-audio",
		"--password-store=basic",
		"--use-mock-keychain",
		"--user-data-dir=" + userDataDir,
	}
	if disableSandbox {
		args = append(args, "--no-sandbox", "--disable-setuid-sandbox", "--disable-dev-shm-usage")
		if goos == "linux" {
			args = append(args, "--no-zygote")
		}
	}
	args = append(args, "about:blank")
	return args
}

// extractDevToolsPort parses the ephemeral port from Chromium's initial stderr output.
func extractDevToolsPort(r io.Reader, timeout time.Duration) (int, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	scanner := bufio.NewScanner(r)
	portChan := make(chan int, 1)
	errChan := make(chan error, 1)

	var stderrMu sync.Mutex
	var stderrLines []string
	recordLine := func(line string) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			return
		}
		stderrMu.Lock()
		if len(stderrLines) < 50 {
			stderrLines = append(stderrLines, trimmed)
		}
		stderrMu.Unlock()
	}
	formatStderr := func() string {
		stderrMu.Lock()
		defer stderrMu.Unlock()
		if len(stderrLines) == 0 {
			return "no stderr output"
		}
		return RedactSecrets(strings.Join(stderrLines, " | "))
	}

	re := regexp.MustCompile(`(?:DevTools listening on ws://(?:127\.0\.0\.1|localhost):|127\.0\.0\.1:)(\d+)`)

	go func() {
		for scanner.Scan() {
			line := scanner.Text()
			recordLine(line)
			matches := re.FindStringSubmatch(line)
			if len(matches) > 1 {
				p, err := strconv.Atoi(matches[1])
				if err == nil {
					portChan <- p
					_, _ = io.Copy(io.Discard, r)
					return
				}
			}
		}
		if err := scanner.Err(); err != nil {
			errChan <- fmt.Errorf("%w (stderr: %s)", err, formatStderr())
		} else {
			errChan <- fmt.Errorf("chromium stderr closed without reporting devtools listening address (stderr: %s)", formatStderr())
		}
	}()

	select {
	case port := <-portChan:
		return port, nil
	case err := <-errChan:
		return 0, err
	case <-time.After(timeout):
		return 0, fmt.Errorf("timeout waiting for chromium devtools port after %v (stderr: %s)", timeout, formatStderr())
	}
}

type cdpTargetInfo struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

const maxCDPDiscoveryBodyBytes = 1 << 20

func fetchCDPDiscoveryJSON(ctx context.Context, client *http.Client, method string, port int, reqPath, label string, dst any) error {
	endpoint := fmt.Sprintf("http://127.0.0.1:%d%s", port, reqPath)
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create %s request: %w", label, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned HTTP %d", label, resp.StatusCode)
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxCDPDiscoveryBodyBytes)).Decode(dst); err != nil {
		return fmt.Errorf("failed to decode %s response: %w", label, err)
	}
	return nil
}

func fetchPageWebSocketURLOnce(ctx context.Context, client *http.Client, port int) (string, error) {
	var targets []cdpTargetInfo
	if err := fetchCDPDiscoveryJSON(ctx, client, http.MethodGet, port, "/json/list", "/json/list", &targets); err != nil {
		return "", err
	}

	for _, t := range targets {
		if t.Type == "page" && t.WebSocketDebuggerURL != "" {
			return t.WebSocketDebuggerURL, nil
		}
	}

	// If targets exist without a page target, try to create one via PUT /json/new.
	var newTarget cdpTargetInfo
	if err := fetchCDPDiscoveryJSON(ctx, client, http.MethodPut, port, "/json/new?about:blank", "/json/new", &newTarget); err != nil {
		return "", err
	}
	if newTarget.WebSocketDebuggerURL == "" {
		return "", errors.New("/json/new response missing webSocketDebuggerUrl")
	}
	return newTarget.WebSocketDebuggerURL, nil
}

// getPageWebSocketURL queries Chromium's HTTP discovery API to find an active page target,
// retrying briefly with backoff to accommodate process startup on loaded hosts.
func getPageWebSocketURL(ctx context.Context, port int) (string, error) {
	return getPageWebSocketURLWithRetry(ctx, port, 10*time.Second, 100*time.Millisecond)
}

func getPageWebSocketURLWithRetry(ctx context.Context, port int, maxWait, backoff time.Duration) (string, error) {
	if backoff <= 0 {
		backoff = 100 * time.Millisecond
	}

	client := &http.Client{Timeout: 3 * time.Second}

	var lastErr error
	// Keep retry exhaustion bound independent from ctx.Deadline() so a context timeout
	// always resolves via ctx.Done()/ctx.Err() instead of racing the retry loop timer.
	deadline := time.Now().Add(maxWait)

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		wsURL, err := fetchPageWebSocketURLOnce(ctx, client, port)
		if err == nil && wsURL != "" {
			return wsURL, nil
		}
		if err != nil {
			lastErr = err
		}

		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !time.Now().Before(deadline) {
			break
		}

		wait := backoff
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			break
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if lastErr != nil {
		return "", fmt.Errorf("retries exhausted connecting to /json/list: %w", lastErr)
	}
	return "", errors.New("no page target discovered in /json/list")
}

// cdpWebSocket provides a minimal, dependency-free RFC 6455 WebSocket client for CDP.
type cdpWebSocket struct {
	conn    net.Conn
	r       *bufio.Reader
	writeMu sync.Mutex

	nextID  int64
	mu      sync.Mutex
	pending map[int64]chan cdpResponse
	events  map[string]map[uint64]chan json.RawMessage
	nextSub uint64
	closed  chan struct{}
}

type cdpResponse struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *cdpError       `json:"error,omitempty"`
}

type cdpMessage struct {
	ID     int64           `json:"id"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *cdpError       `json:"error,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpError) Error() string {
	return fmt.Sprintf("CDP error %d: %s", e.Code, RedactSecrets(e.Message))
}

func filePathToURI(path string) string {
	slash := filepath.ToSlash(filepath.Clean(path))
	if strings.HasPrefix(slash, "//") {
		trimmed := strings.TrimPrefix(slash, "//")
		if host, rest, ok := strings.Cut(trimmed, "/"); ok {
			return (&url.URL{Scheme: "file", Host: host, Path: "/" + rest}).String()
		}
	}
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

func isTransientCDPContextErr(err error) bool {
	var cdpErr *cdpError
	if !errors.As(err, &cdpErr) {
		return false
	}
	if cdpErr.Code != -32000 {
		return false
	}
	return strings.Contains(cdpErr.Message, "Execution context was destroyed") ||
		strings.Contains(cdpErr.Message, "Cannot find context")
}

func waitCDPNavSettling(ctx context.Context, loadCh <-chan json.RawMessage, closed <-chan struct{}) error {
	timer := time.NewTimer(25 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-loadCh:
		return nil
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		return errors.New("CDP websocket closed")
	}
}

func evaluateCDPWithRetry(ctx context.Context, ws *cdpWebSocket, evalParams map[string]interface{}, loadCh <-chan json.RawMessage) (json.RawMessage, error) {
	const maxAttempts = 20
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		raw, err := ws.Call(ctx, "Runtime.evaluate", evalParams)
		if err == nil {
			return raw, nil
		}
		lastErr = err
		if !isTransientCDPContextErr(err) || attempt == maxAttempts-1 {
			return nil, err
		}
		if werr := waitCDPNavSettling(ctx, loadCh, ws.closed); werr != nil {
			return nil, werr
		}
	}
	return nil, lastErr
}

func awaitDocumentAndFonts(ctx context.Context, ws *cdpWebSocket, loadCh <-chan json.RawMessage) error {
	const fontAwaitExpr = `new Promise((resolve) => {
		const deadline = Date.now() + 5000;
		function check() {
			if (window.location.protocol === 'file:' && document.readyState === 'complete') {
				if (document.fonts && document.fonts.ready) {
					Promise.race([
						document.fonts.ready.catch(() => {}),
						new Promise((r) => setTimeout(r, 5000))
					]).then(() => resolve(true));
				} else {
					resolve(true);
				}
				return;
			}
			if (Date.now() >= deadline) {
				resolve(false);
				return;
			}
			setTimeout(check, 10);
		}
		check();
	})`

	evalFontParams := map[string]interface{}{
		"expression":    fontAwaitExpr,
		"awaitPromise":  true,
		"returnByValue": true,
	}

	const maxAttempts = 20
	for attempt := 0; attempt < maxAttempts; attempt++ {
		raw, err := evaluateCDPWithRetry(ctx, ws, evalFontParams, loadCh)
		if err != nil {
			return err
		}
		var evalResp struct {
			Result struct {
				Value bool `json:"value"`
			} `json:"result"`
		}
		if uerr := json.Unmarshal(raw, &evalResp); uerr != nil {
			return fmt.Errorf("failed to parse font wait response: %w", uerr)
		}
		if evalResp.Result.Value {
			return nil
		}
		if attempt < maxAttempts-1 {
			if werr := waitCDPNavSettling(ctx, loadCh, ws.closed); werr != nil {
				return werr
			}
		}
	}
	return errors.New("document did not reach ready file:// state before font wait timeout")
}

// parseCDPLoopbackWebSocketURL validates that wsURL uses the ws:// scheme and targets
// an explicit loopback host (127.0.0.1, ::1, or localhost only), returning the parsed URL
// and normalized literal loopback host:port dial address (normalizing localhost to 127.0.0.1).
func parseCDPLoopbackWebSocketURL(wsURL string) (*url.URL, string, error) {
	if strings.TrimSpace(wsURL) == "" {
		return nil, "", errors.New("empty CDP websocket URL")
	}

	u, err := url.Parse(wsURL)
	if err != nil {
		// Redact before url.Error.Error() applies %q escaping (e.g. \x7f -> f before ghp_ or \\ in Windows paths).
		var uerr *url.Error
		if errors.As(err, &uerr) && uerr != nil {
			innerMsg := ""
			if uerr.Err != nil {
				innerMsg = RedactSecrets(uerr.Err.Error())
			}
			return nil, "", fmt.Errorf("invalid websocket URL: %w", &url.Error{
				Op:  uerr.Op,
				URL: RedactSecrets(uerr.URL),
				Err: errors.New(innerMsg),
			})
		}
		return nil, "", fmt.Errorf("invalid websocket URL: %s", RedactSecrets(err.Error()))
	}

	if u.Scheme != "ws" {
		return nil, "", fmt.Errorf("refusing non-ws CDP websocket scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, "", errors.New("refusing CDP websocket URL with userinfo")
	}

	hostname := strings.ToLower(u.Hostname())
	dialHost := hostname
	switch hostname {
	case "127.0.0.1", "::1":
	case "localhost":
		dialHost = "127.0.0.1"
	default:
		return nil, "", fmt.Errorf("refusing non-loopback CDP websocket host %q", u.Hostname())
	}

	port := u.Port()
	if port == "" {
		port = "80"
	} else {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return nil, "", fmt.Errorf("invalid CDP websocket port %q", port)
		}
	}

	return u, net.JoinHostPort(dialHost, port), nil
}

func dialCDPWebSocket(ctx context.Context, wsURL string) (*cdpWebSocket, error) {
	var d net.Dialer
	return dialCDPWebSocketWithDialer(ctx, wsURL, d.DialContext)
}

func dialCDPWebSocketWithDialer(ctx context.Context, wsURL string, dialContext func(context.Context, string, string) (net.Conn, error)) (*cdpWebSocket, error) {
	u, dialAddr, err := parseCDPLoopbackWebSocketURL(wsURL)
	if err != nil {
		return nil, err
	}

	conn, err := dialContext(ctx, "tcp", dialAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to dial CDP host %q: %w", dialAddr, err)
	}

	// Generate 16 random bytes for Sec-WebSocket-Key
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		conn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(nonce)

	// Send HTTP WebSocket upgrade request
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	req := fmt.Sprintf("GET %s HTTP/1.1\r\n"+
		"Host: %s\r\n"+
		"Upgrade: websocket\r\n"+
		"Connection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\n"+
		"Sec-WebSocket-Version: 13\r\n\r\n", path, dialAddr, secKey)

	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to write websocket upgrade: %w", err)
	}

	reader := bufio.NewReader(conn)
	respLine, err := reader.ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to read websocket handshake response: %w", err)
	}

	if !strings.Contains(respLine, "101") {
		conn.Close()
		return nil, fmt.Errorf("websocket upgrade rejected: %s", strings.TrimSpace(respLine))
	}

	// Read remaining HTTP headers until empty line
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("error reading handshake headers: %w", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	ws := &cdpWebSocket{
		conn:    conn,
		r:       reader,
		pending: make(map[int64]chan cdpResponse),
		events:  make(map[string]map[uint64]chan json.RawMessage),
		closed:  make(chan struct{}),
	}

	go ws.readLoop()

	return ws, nil
}

// Subscribe registers a buffered channel to receive CDP event params for the given method.
func (ws *cdpWebSocket) Subscribe(method string) (<-chan json.RawMessage, func()) {
	ch := make(chan json.RawMessage, 16)
	ws.mu.Lock()
	if ws.events == nil {
		ws.events = make(map[string]map[uint64]chan json.RawMessage)
	}
	if ws.events[method] == nil {
		ws.events[method] = make(map[uint64]chan json.RawMessage)
	}
	ws.nextSub++
	subID := ws.nextSub
	ws.events[method][subID] = ch
	ws.mu.Unlock()

	unsub := func() {
		ws.mu.Lock()
		if subs, ok := ws.events[method]; ok {
			delete(subs, subID)
			if len(subs) == 0 {
				delete(ws.events, method)
			}
		}
		ws.mu.Unlock()
	}
	return ch, unsub
}

func (ws *cdpWebSocket) Close() error {
	ws.mu.Lock()
	select {
	case <-ws.closed:
		ws.mu.Unlock()
		return nil
	default:
		close(ws.closed)
	}
	ws.mu.Unlock()

	return ws.conn.Close()
}

func (ws *cdpWebSocket) Call(ctx context.Context, method string, params interface{}) (json.RawMessage, error) {
	id := atomic.AddInt64(&ws.nextID, 1)

	respChan := make(chan cdpResponse, 1)
	ws.mu.Lock()
	select {
	case <-ws.closed:
		ws.mu.Unlock()
		return nil, errors.New("CDP websocket closed")
	default:
	}
	ws.pending[id] = respChan
	ws.mu.Unlock()

	defer func() {
		ws.mu.Lock()
		delete(ws.pending, id)
		ws.mu.Unlock()
	}()

	cmd := map[string]interface{}{
		"id":     id,
		"method": method,
	}
	if params != nil {
		cmd["params"] = params
	}

	data, err := json.Marshal(cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal CDP command: %w", err)
	}

	if err := ws.writeTextFrame(data); err != nil {
		return nil, fmt.Errorf("failed to send CDP frame: %w", err)
	}

	select {
	case resp := <-respChan:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-ws.closed:
		return nil, errors.New("CDP websocket closed")
	}
}

func (ws *cdpWebSocket) writeTextFrame(payload []byte) error {
	ws.writeMu.Lock()
	defer ws.writeMu.Unlock()

	length := len(payload)
	b0 := byte(0x81) // FIN=1, Opcode=1 (Text)

	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		maskKey = [4]byte{0x23, 0x45, 0x67, 0x89}
	}

	var header []byte
	if length < 126 {
		header = []byte{b0, byte(0x80 | length)}
	} else if length <= 65535 {
		header = make([]byte, 4)
		header[0] = b0
		header[1] = byte(0x80 | 126)
		binary.BigEndian.PutUint16(header[2:4], uint16(length))
	} else {
		header = make([]byte, 10)
		header[0] = b0
		header[1] = byte(0x80 | 127)
		binary.BigEndian.PutUint64(header[2:10], uint64(length))
	}

	maskedPayload := make([]byte, length)
	for i := range payload {
		maskedPayload[i] = payload[i] ^ maskKey[i%4]
	}

	var buf bytes.Buffer
	buf.Grow(len(header) + 4 + length)
	buf.Write(header)
	buf.Write(maskKey[:])
	buf.Write(maskedPayload)

	_, err := ws.conn.Write(buf.Bytes())
	return err
}

func (ws *cdpWebSocket) readLoop() {
	for {
		msg, err := ws.readMessage()
		if err != nil {
			_ = ws.Close()
			return
		}

		var frame cdpMessage
		if err := json.Unmarshal(msg, &frame); err != nil {
			continue
		}

		if frame.ID != 0 {
			ws.mu.Lock()
			ch, ok := ws.pending[frame.ID]
			ws.mu.Unlock()
			if ok {
				ch <- cdpResponse{
					ID:     frame.ID,
					Result: frame.Result,
					Error:  frame.Error,
				}
			}
			continue
		}

		if frame.Method != "" {
			ws.mu.Lock()
			var targets []chan json.RawMessage
			if subs, ok := ws.events[frame.Method]; ok && len(subs) > 0 {
				targets = make([]chan json.RawMessage, 0, len(subs))
				for _, ch := range subs {
					targets = append(targets, ch)
				}
			}
			ws.mu.Unlock()
			for _, ch := range targets {
				select {
				case ch <- frame.Params:
				default:
				}
			}
		}
	}
}

func (ws *cdpWebSocket) readMessage() ([]byte, error) {
	var fullMessage bytes.Buffer

	for {
		header := make([]byte, 2)
		if _, err := io.ReadFull(ws.r, header); err != nil {
			return nil, err
		}

		fin := (header[0] & 0x80) != 0
		opcode := header[0] & 0x0F

		if opcode == 0x08 { // Connection Close
			return nil, io.EOF
		}

		isMasked := (header[1] & 0x80) != 0
		payloadLen := int64(header[1] & 0x7F)

		if payloadLen == 126 {
			ext := make([]byte, 2)
			if _, err := io.ReadFull(ws.r, ext); err != nil {
				return nil, err
			}
			payloadLen = int64(binary.BigEndian.Uint16(ext))
		} else if payloadLen == 127 {
			ext := make([]byte, 8)
			if _, err := io.ReadFull(ws.r, ext); err != nil {
				return nil, err
			}
			payloadLen = int64(binary.BigEndian.Uint64(ext))
		}

		var mask [4]byte
		if isMasked {
			if _, err := io.ReadFull(ws.r, mask[:]); err != nil {
				return nil, err
			}
		}

		if payloadLen > 50*1024*1024 {
			return nil, fmt.Errorf("CDP message payload exceeds 50MB: %d", payloadLen)
		}

		chunk := make([]byte, payloadLen)
		if _, err := io.ReadFull(ws.r, chunk); err != nil {
			return nil, err
		}

		if isMasked {
			for i := range chunk {
				chunk[i] ^= mask[i%4]
			}
		}

		fullMessage.Write(chunk)
		if fin {
			break
		}
	}

	return fullMessage.Bytes(), nil
}
