package scraper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
)

var (
	sizeRe    = regexp.MustCompile(`"size"\s*:\s*"([^"]+)"`)
	ratingRe  = regexp.MustCompile(`title="([^"]+?)\s*/\s*5"`)
	recRateRe = regexp.MustCompile(`"recommended(?:Rate|Percent|Value)"\s*:\s*([\d.]+)`)
)

// ParseProduct turns one product page into a Product record. Fields the
// page does not carry are left zero/empty — the parser never fails on a
// missing optional field.
func (c *Client) ParseProduct(productURL string, body []byte) (*Product, error) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", productURL, err)
	}
	ld := extractJSONLDProduct(body)

	p := &Product{
		ProductURL: productURL,
		ScrapedAt:  time.Now().UTC(),
	}
	p.ProductNumber = skuFromURL(productURL)
	if m := str(ld, "sku"); m != "" {
		p.ProductNumber = m
	}
	p.ProductName = firstNonEmpty(str(ld, "name"), textOf(doc, `[data-testid="product-title"]`))
	p.DescGeneral = str(ld, "description")
	p.Category = str(ld, "category")

	// breadcrumb
	if bc, ok := ld["breadcrumb_list"].([]any); ok {
		var parts []string
		for _, item := range bc {
			if m, ok := item.(map[string]any); ok {
				if t := str(m, "text"); t != "" {
					parts = append(parts, t)
				}
			}
		}
		p.BreadcrumbCategory = strings.Join(parts, " > ")
	}

	// images
	if imgs, ok := ld["image"].([]any); ok {
		for _, im := range imgs {
			switch v := im.(type) {
			case string:
				p.ImageURLs = append(p.ImageURLs, v)
			case map[string]any:
				if u := str(v, "contentUrl"); u != "" {
					p.ImageURLs = append(p.ImageURLs, u)
				} else if u := str(v, "url"); u != "" {
					p.ImageURLs = append(p.ImageURLs, u)
				}
			}
		}
	}

	// rating
	if ar, ok := ld["aggregateRating"].(map[string]any); ok {
		p.OverallRating = num(ar, "ratingValue")
		p.ReviewCount = int(num(ar, "reviewCount"))
	}
	if p.OverallRating == 0 {
		// fallback: DOM "4.9 (31)"
		if t := textOf(doc, `[data-auto-id="product-rating-review-count"]`); t != "" {
			re := regexp.MustCompile(`([\d.]+)\s*\((\d+)\)`)
			if mm := re.FindStringSubmatch(t); mm != nil {
				p.OverallRating, _ = strconv.ParseFloat(mm[1], 64)
				p.ReviewCount, _ = strconv.Atoi(mm[2])
			}
		}
	}

	// pricing
	if offers, ok := ld["offers"].(map[string]any); ok {
		p.Pricing = &Pricing{
			Price:        int(num(offers, "price")),
			Currency:     str(offers, "priceCurrency"),
			Availability: str(offers, "availability"),
		}
		if pi, ok := offers["pricing_information"].(map[string]any); ok {
			if p.Pricing.Price == 0 {
				p.Pricing.Price = int(num(pi, "currentPrice"))
			}
			if op := num(pi, "listPrice"); op > 0 && op != float64(p.Pricing.Price) {
				p.Pricing.OriginalPrice = int(op)
			}
		}
	}
	if p.Pricing == nil {
		if t := textOf(doc, `[data-testid="main-price"]`); t != "" {
			if price := parseYen(t); price > 0 {
				p.Pricing = &Pricing{Price: price, Currency: "JPY"}
			}
		}
	}

	// shipping / return notices: JSON-LD shippingDetails + DOM testids
	p.ShippingReturnNotices = shippingNotices(ld, doc)

	// available sizes from embedded JSON, deduped in order
	seenSize := map[string]bool{}
	for _, m := range sizeRe.FindAllStringSubmatch(string(body), -1) {
		s := strings.TrimSpace(m[1])
		if s != "" && !seenSize[s] {
			seenSize[s] = true
			p.AvailableSizes = append(p.AvailableSizes, s)
		}
	}

	// keywords: meta keywords, merged comma-separated
	if mk := doc.Find(`meta[name="keywords"]`).AttrOr("content", ""); mk != "" {
		p.Keywords = strings.TrimSpace(mk)
	}
	if kw := str(ld, "keywords"); kw != "" {
		if p.Keywords != "" {
			p.Keywords += ", " + kw
		} else {
			p.Keywords = kw
		}
	}

	// sub-ratings: elements with title="X / 5"
	p.SubRating = parseSubRatings(doc)

	// recommended rate
	if mm := recRateRe.FindStringSubmatch(string(body)); mm != nil {
		p.RecommendedRate, _ = strconv.ParseFloat(mm[1], 64)
	}

	// reviews from JSON-LD
	p.Reviews = parseReviews(ld)

	// itemized description + special functions + sense of size + desc title
	p.DescItemized, p.SpecialFunctions = parseDescriptionSections(doc)
	p.SenseOfSize = textOf(doc, `[data-testid*="size-feedback"], [data-testid*="sense-of-size"]`)
	p.DescTitle = textOf(doc, `[data-testid*="description-title"], [data-testid*="product-description"] h2, [data-testid*="product-description"] h3`)

	// size chart (follows size_chart_link unless it is the NA placeholder)
	p.SizeChart = c.fetchSizeChart(ld, productURL)

	// related products
	p.RelatedProducts = parseRelatedProducts(doc)

	return p, nil
}

func extractJSONLDProduct(body []byte) map[string]any {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var found map[string]any
	doc.Find(`script[type="application/ld+json"]`).Each(func(_ int, s *goquery.Selection) {
		if found != nil {
			return
		}
		var v any
		if json.Unmarshal([]byte(strings.TrimSpace(s.Text())), &v) != nil {
			return
		}
		found = findProduct(v)
	})
	return found
}

func findProduct(v any) map[string]any {
	switch t := v.(type) {
	case map[string]any:
		if isProductType(t["@type"]) {
			return t
		}
		if g, ok := t["@graph"]; ok {
			return findProduct(g)
		}
	case []any:
		for _, item := range t {
			if p := findProduct(item); p != nil {
				return p
			}
		}
	}
	return nil
}

func isProductType(v any) bool {
	switch t := v.(type) {
	case string:
		return t == "Product"
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok && s == "Product" {
				return true
			}
		}
	}
	return false
}

func shippingNotices(ld map[string]any, doc *goquery.Document) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if offers, ok := ld["offers"].(map[string]any); ok {
		if sd, ok := offers["shippingDetails"].(map[string]any); ok {
			if v := num(sd, "value"); v > 0 {
				add(fmt.Sprintf("Shipping: ¥%d", int(v)))
			}
			if r := str(sd, "shippingRate"); r != "" {
				add(r)
			}
			if r := str(sd, "shippingDestination"); r != "" {
				add(r)
			}
		}
	}
	doc.Find(`[data-testid*="shipping"], [data-testid*="return"], [data-testid*="delivery"]`).Each(func(_ int, s *goquery.Selection) {
		add(s.Text())
	})
	return out
}

func parseSubRatings(doc *goquery.Document) SubRatings {
	var sr SubRatings
	doc.Find("[title]").Each(func(_ int, s *goquery.Selection) {
		title := s.AttrOr("title", "")
		m := ratingRe.FindStringSubmatch(`title="` + title + `"`)
		if m == nil {
			return
		}
		val := strings.TrimSpace(m[1])
		// identify the dimension from nearby label text
		label := strings.ToLower(s.Parent().Text() + " " + s.Text())
		switch {
		case strings.Contains(label, "フィット") || strings.Contains(label, "サイズ感") || strings.Contains(label, "fit"):
			if sr.Fit == "" {
				sr.Fit = val
			}
		case strings.Contains(label, "丈") || strings.Contains(label, "length"):
			if sr.Length == "" {
				sr.Length = val
			}
		case strings.Contains(label, "素材") || strings.Contains(label, "material"):
			if sr.Material == "" {
				sr.Material = val
			}
		case strings.Contains(label, "着用感") || strings.Contains(label, "comfort"):
			if sr.Comfort == "" {
				sr.Comfort = val
			}
		}
	})
	return sr
}

func parseReviews(ld map[string]any) []Review {
	raw, ok := ld["review"]
	if !ok || raw == nil {
		return nil
	}
	var items []any
	switch t := raw.(type) {
	case []any:
		items = t
	case map[string]any:
		items = []any{t}
	default:
		return nil
	}
	var out []Review
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		r := Review{}
		if rr, ok := m["reviewRating"].(map[string]any); ok {
			r.Rating = num(rr, "ratingValue")
		}
		r.Date = firstNonEmpty(str(m, "datePublished"), str(m, "dateCreated"))
		r.Title = str(m, "name")
		r.Description = str(m, "reviewBody")
		if a, ok := m["author"].(map[string]any); ok {
			r.ReviewerID = firstNonEmpty(str(a, "name"), str(a, "@id"))
		} else {
			r.ReviewerID = str(m, "author")
		}
		if rec, ok := m["recommended"]; ok {
			r.Recommended, _ = rec.(bool)
		}
		r.Helpful = int(num(m, "helpfulVoteCount"))
		if r.Helpful == 0 {
			r.Helpful = int(num(m, "thumbsUpCount"))
		}
		r.Badge = firstNonEmpty(str(m, "reviewBadge"), str(m, "badge"))
		out = append(out, r)
	}
	return out
}

func parseDescriptionSections(doc *goquery.Document) (itemized, special []string) {
	doc.Find(`[data-testid*="feature"] li, [data-testid*="description"] li, [data-testid*="itemized"] li`).Each(func(_ int, s *goquery.Selection) {
		if t := strings.TrimSpace(s.Text()); t != "" {
			itemized = append(itemized, t)
		}
	})
	doc.Find(`[data-testid*="special"]`).Each(func(_ int, s *goquery.Selection) {
		if t := strings.TrimSpace(s.Text()); t != "" {
			special = append(special, t)
		}
	})
	return
}

func (c *Client) fetchSizeChart(ld map[string]any, productURL string) []SizeChartRow {
	link := str(ld, "size_chart_link")
	if link == "" || strings.Contains(link, "size-chart-NA") {
		return nil
	}
	if !strings.HasPrefix(link, "http") {
		link = "https://www.adidas.jp" + link
	}
	c.throttle()
	req, err := http.NewRequest(http.MethodGet, link, nil)
	if err != nil {
		return nil
	}
	setChromeHeaders(req)
	resp, err := c.newHTTPClient().Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil
	}
	return parseSizeChartTable(body)
}

// parseSizeChartTable extracts an ordered []SizeChartRow from the first
// table found: first column is the size, remaining columns keyed by header.
func parseSizeChartTable(body []byte) []SizeChartRow {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var raw [][]string
	doc.Find("table").First().Find("tr").Each(func(_ int, tr *goquery.Selection) {
		var cells []string
		tr.Find("th, td").Each(func(_ int, td *goquery.Selection) {
			cells = append(cells, strings.TrimSpace(td.Text()))
		})
		if len(cells) == 0 {
			return
		}
		raw = append(raw, cells)
	})
	if len(raw) < 2 {
		return nil
	}
	header := raw[0]
	var out []SizeChartRow
	for _, r := range raw[1:] {
		row := SizeChartRow{}
		for i, cell := range r {
			if i < len(header) && header[i] != "" {
				row[header[i]] = cell
			}
		}
		if len(row) > 0 {
			out = append(out, row)
		}
	}
	return out
}

func parseRelatedProducts(doc *goquery.Document) []RelatedProduct {
	sectionNames := []string{"関連商品", "この商品と類似商品", "類似商品", "recommended", "related"}
	var out []RelatedProduct
	seen := map[string]bool{}

	// Candidate section containers: headings carrying one of the section names.
	doc.Find("h1, h2, h3, h4, [data-testid*='title'], [data-testid*='heading']").Each(func(_ int, h *goquery.Selection) {
		ht := strings.TrimSpace(h.Text())
		if ht == "" {
			return
		}
		lower := strings.ToLower(ht)
		matched := ""
		for _, name := range sectionNames {
			if strings.Contains(ht, name) || strings.Contains(lower, name) {
				matched = name
				break
			}
		}
		if matched == "" {
			return
		}
		// walk up to a container that holds product links
		container := h.Parent()
		for i := 0; i < 4; i++ {
			if container.Length() == 0 {
				break
			}
			if container.Find(`a[href*=".html"]`).Length() > 0 {
				break
			}
			container = container.Parent()
		}
		container.Find(`a[href*=".html"]`).Each(func(_ int, a *goquery.Selection) {
			href, _ := a.Attr("href")
			href = strings.TrimSpace(href)
			if href == "" || seen[href] {
				return
			}
			seen[href] = true
			rp := RelatedProduct{Section: matched, URL: href}
			rp.SKU = skuFromURL(href)
			if img := a.Find("img").First(); img.Length() > 0 {
				rp.Name = firstNonEmpty(img.AttrOr("alt", ""), rp.Name)
				rp.Image = img.AttrOr("src", "")
			}
			rp.Name = firstNonEmpty(rp.Name, a.AttrOr("title", ""), a.AttrOr("aria-label", ""))
			text := a.Text()
			if price := parseYen(text); price > 0 {
				rp.Price = price
			}
			if re := regexp.MustCompile(`(\d\.\d)\s*\(`); re.MatchString(text) {
				m := re.FindStringSubmatch(text)
				rp.Rating, _ = strconv.ParseFloat(m[1], 64)
			}
			for _, badge := range []string{"新着", "セール", "限定", "トレンド", "NEW", "SALE"} {
				if strings.Contains(text, badge) {
					rp.Badge = badge
					break
				}
			}
			out = append(out, rp)
		})
	})
	return out
}

func skuFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	base := u.Path
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	return strings.TrimSuffix(base, ".html")
}

func parseYen(s string) int {
	re := regexp.MustCompile(`¥\s*([\d,]+)`)
	m := re.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
	if err != nil {
		return 0
	}
	return n
}

func textOf(doc *goquery.Document, sel string) string {
	return strings.TrimSpace(doc.Find(sel).First().Text())
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func str(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func num(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case string:
		f, _ := strconv.ParseFloat(v, 64)
		return f
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return 0
}

