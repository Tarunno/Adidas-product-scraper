package scraper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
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

// ParseProduct turns one product page into a Product record. The primary
// source is the Next.js __NEXT_DATA__ blob; JSON-LD and DOM parsing act as
// fallbacks for fields it does not carry. Fields the page does not have are
// left zero/empty — the parser never fails on a missing optional field.
func (c *Client) ParseProduct(productURL string, body []byte) (*Product, error) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", productURL, err)
	}

	p := &Product{
		ProductURL: productURL,
		ScrapedAt:  time.Now().UTC(),
	}
	p.ProductNumber = skuFromURL(productURL)

	sizeChartID := ""
	if next := extractNextData(body); next != nil {
		sizeChartID = parseNextData(p, next)
	}

	ld := extractJSONLDProduct(body)
	applyJSONLD(p, ld, doc)
	applyDOM(p, doc, body)
	if sizeChartID == "" {
		sizeChartID = sizeChartIDFromLink(str(ld, "size_chart_link"))
	}

	// Size chart: JSON API first, HTML table fallback.
	p.SizeChart = c.fetchSizeChart(p.ProductNumber, sizeChartID, doc)

	return p, nil
}

// extractNextData returns the parsed script#__NEXT_DATA__ JSON object.
func extractNextData(body []byte) map[string]any {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var out map[string]any
	doc.Find(`script#__NEXT_DATA__`).Each(func(_ int, s *goquery.Selection) {
		if out != nil {
			return
		}
		var v any
		if json.Unmarshal([]byte(strings.TrimSpace(s.Text())), &v) == nil {
			if m, ok := v.(map[string]any); ok {
				out = m
			}
		}
	})
	return out
}

// parseNextData fills the Product from the __NEXT_DATA__ blob and returns
// the size-chart id found there (empty when absent).
func parseNextData(p *Product, next map[string]any) string {
	props := firstMap(next["props"])
	pageProps := firstMap(props["pageProps"])
	if pageProps == nil {
		return ""
	}
	initialState := firstMap(pageProps["initialState"])
	ps := firstMap(initialState["productStore"])
	products := firstMap(ps["products"])

	var data map[string]any
	for _, v := range products {
		if m := firstMap(firstMap(v)["data"]); m != nil {
			data = m
			break
		}
	}
	if data == nil {
		return ""
	}
	sizeChartID := str(firstMap(data["attribute_list"]), "size_chart_id")

	// identity
	if id := str(data, "id"); id != "" {
		p.ProductNumber = id
	}
	p.ProductName = firstNonEmpty(str(data, "name"), str(data, "productName"), p.ProductName)

	// breadcrumb / category
	if bc, ok := data["breadcrumb_list"].([]any); ok {
		var parts []string
		for _, item := range bc {
			if m, ok := item.(map[string]any); ok {
				if t := str(m, "text"); t != "" {
					parts = append(parts, t)
				}
			}
		}
		p.BreadcrumbCategory = strings.Join(parts, " > ")
		if len(parts) > 0 {
			p.Category = parts[len(parts)-1]
		}
	}
	if p.Category == "" {
		p.Category = str(data, "product_type")
	}

	// pricing
	if pi := firstMap(data["pricing_information"]); pi != nil {
		p.Pricing = &Pricing{
			Price:        int(num(pi, "currentPrice")),
			Currency:     "JPY",
			OriginalPrice: int(num(pi, "standard_price")),
		}
		if p.Pricing.OriginalPrice == 0 {
			p.Pricing.OriginalPrice = int(num(pi, "listPrice"))
		}
	}

	// images, in listing order
	if assets, ok := data["product_listing_assets"].([]any); ok {
		for _, a := range assets {
			if m, ok := a.(map[string]any); ok {
				if u := str(m, "image_url"); u != "" {
					p.ImageURLs = append(p.ImageURLs, u)
				}
			}
		}
	}

	// available sizes, deduped in order
	if vl, ok := data["variation_list"].([]any); ok {
		seen := map[string]bool{}
		for _, v := range vl {
			if m, ok := v.(map[string]any); ok {
				if s := str(m, "size"); s != "" && !seen[s] {
					seen[s] = true
					p.AvailableSizes = append(p.AvailableSizes, s)
				}
			}
		}
	}

	// description
	if pd := firstMap(data["product_description"]); pd != nil {
		p.DescTitle = firstNonEmpty(str(pd, "title"), str(pd, "subtitle"))
		p.DescGeneral = str(pd, "text")
		if usps, ok := pd["usps"].([]any); ok {
			for _, u := range usps {
				switch t := u.(type) {
				case string:
					if s := strings.TrimSpace(t); s != "" {
						p.DescItemized = append(p.DescItemized, s)
					}
				case map[string]any:
					if s := firstNonEmpty(str(t, "text"), str(t, "title")); s != "" {
						p.DescItemized = append(p.DescItemized, s)
					}
				}
			}
		}
	}

	// keywords: one comma-separated column
	if mk := firstMap(data["meta_data"]); mk != nil {
		p.Keywords = str(mk, "keywords")
	}

	// related products (color variations / related links)
	if ll, ok := data["product_link_list"].([]any); ok {
		p.RelatedProducts = relatedFromLinkList(ll)
	}

	// ratings + reviews from the dehydrated react-query cache / state
	applyRatings(p, firstMap(pageProps["dehydratedState"]), initialState)

	return sizeChartID
}

// relatedFromLinkList maps __NEXT_DATA__ product_link_list entries to
// RelatedProduct records.
func relatedFromLinkList(items []any) []RelatedProduct {
	var out []RelatedProduct
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rp := RelatedProduct{
			Section: str(m, "type"),
			Name:    str(m, "name"),
			SKU:     str(m, "productId"),
			Image:   str(m, "image"),
			URL:     str(m, "url"),
			Badge:   str(m, "badge_text"),
		}
		if rp.URL != "" && !strings.HasPrefix(rp.URL, "http") {
			rp.URL = "https://www.adidas.jp" + rp.URL
		}
		if pi := firstMap(m["pricing_information"]); pi != nil {
			rp.Price = int(num(pi, "standard_price"))
		}
		if rp.Price == 0 {
			if pis, ok := m["price_information"].([]any); ok {
				for _, v := range pis {
					if vm, ok := v.(map[string]any); ok {
						if val := int(num(vm, "value")); val > 0 {
							rp.Price = val
							break
						}
					}
				}
			}
		}
		if rp.SKU == "" && rp.URL != "" {
			rp.SKU = skuFromURL(rp.URL)
		}
		out = append(out, rp)
	}
	return out
}

// applyRatings reads the react-query cache (dehydratedState.queries) for
// /api/ratings responses. Several locale variants exist for the same base
// model; the variant with the highest reviewCount is the real one.
func applyRatings(p *Product, dehydratedState, initialState map[string]any) {
	if dehydratedState != nil {
		if queries, ok := dehydratedState["queries"].([]any); ok {
			var best map[string]any
			for _, q := range queries {
				qm, ok := q.(map[string]any)
				if !ok {
					continue
				}
				key, ok := qm["queryKey"].([]any)
				if !ok || len(key) == 0 {
					continue
				}
				if !strings.Contains(fmt.Sprint(key[0]), "/api/ratings") {
					continue
				}
				st := firstMap(qm["state"])
				if st == nil {
					continue
				}
				d := firstMap(st["data"])
				if d == nil {
					continue
				}
				if best == nil || num(d, "reviewCount") > num(best, "reviewCount") {
					best = d
				}
			}
			if best != nil {
				applyRatingData(p, best)
			}
		}
	}

	// Individual reviews, when the page embeds them.
	if rr := firstMap(initialState["ratingsReviews"]); rr != nil {
		if items, ok := rr["reviews"].([]any); ok && len(items) > 0 {
			p.Reviews = reviewsFromSlice(items)
		}
	}
}

func applyRatingData(p *Product, d map[string]any) {
	p.OverallRating = num(d, "overallRating")
	p.ReviewCount = int(num(d, "reviewCount"))
	p.RecommendedRate = num(d, "recommendationPercentage")

	if srs, ok := d["secondaryRatings"].([]any); ok {
		var fit *map[string]any
		var sr SubRatings
		for _, item := range srs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name := str(m, "name")
			label := firstNonEmpty(str(m, "label"), name)
			avg := num(m, "averageRating")
			minL := str(firstMap(m["minLabel"]), "value")
			maxL := str(firstMap(m["maxLabel"]), "value")
			desc := fmt.Sprintf("%s %.1f", label, avg)
			if minL != "" || maxL != "" {
				desc += fmt.Sprintf(" (%s〜%s)", minL, maxL)
			}
			switch name {
			case "Fit":
				f := m
				fit = &f
				sr.Fit = desc
			case "Length":
				sr.Length = desc
			case "Comfort":
				sr.Comfort = desc
			case "Quality":
				sr.Material = desc
			}
		}
		p.SubRating = sr
		if fit != nil {
			p.SenseOfSize = fmt.Sprintf("%s %.1f/%.0f",
				firstNonEmpty(str(*fit, "label"), "Fit"),
				num(*fit, "averageRating"),
				num(*fit, "valueRange"))
		}
	}
}

// applyJSONLD fills Product fields from JSON-LD that __NEXT_DATA__ missed.
func applyJSONLD(p *Product, ld map[string]any, doc *goquery.Document) {
	if ld == nil {
		return
	}
	if p.ProductNumber == "" || p.ProductNumber == skuFromURL(p.ProductURL) {
		if m := str(ld, "sku"); m != "" {
			p.ProductNumber = m
		}
	}
	p.ProductName = firstNonEmpty(p.ProductName, str(ld, "name"))
	p.DescGeneral = firstNonEmpty(p.DescGeneral, str(ld, "description"))
	p.Category = firstNonEmpty(p.Category, str(ld, "category"))

	if bc, ok := ld["breadcrumb_list"].([]any); ok {
		var parts []string
		for _, item := range bc {
			if m, ok := item.(map[string]any); ok {
				if t := str(m, "text"); t != "" {
					parts = append(parts, t)
				}
			}
		}
		p.BreadcrumbCategory = firstNonEmpty(p.BreadcrumbCategory, strings.Join(parts, " > "))
	}

	if imgs, ok := ld["image"].([]any); ok && len(p.ImageURLs) == 0 {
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

	if ar, ok := ld["aggregateRating"].(map[string]any); ok {
		if p.OverallRating == 0 {
			p.OverallRating = num(ar, "ratingValue")
		}
		if p.ReviewCount == 0 {
			p.ReviewCount = int(num(ar, "reviewCount"))
		}
	}

	if offers, ok := ld["offers"].(map[string]any); ok && p.Pricing == nil {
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

	if kw := str(ld, "keywords"); kw != "" && p.Keywords == "" {
		p.Keywords = kw
	}

	if len(p.Reviews) == 0 {
		p.Reviews = parseReviews(ld)
	}

	if len(p.ShippingReturnNotices) == 0 {
		p.ShippingReturnNotices = shippingNotices(ld, doc)
	}
}

// applyDOM fills remaining fields from DOM / raw-body regexes.
func applyDOM(p *Product, doc *goquery.Document, body []byte) {
	if p.ProductName == "" {
		p.ProductName = textOf(doc, `[data-testid="product-title"]`)
	}
	if p.DescGeneral == "" {
		p.DescGeneral = textOf(doc, `[data-testid*="product-description"]`)
	}
	if p.Pricing == nil {
		if t := textOf(doc, `[data-testid="main-price"]`); t != "" {
			if price := parseYen(t); price > 0 {
				p.Pricing = &Pricing{Price: price, Currency: "JPY"}
			}
		}
	}
	if p.OverallRating == 0 {
		if t := textOf(doc, `[data-auto-id="product-rating-review-count"]`); t != "" {
			re := regexp.MustCompile(`([\d.]+)\s*\((\d+)\)`)
			if mm := re.FindStringSubmatch(t); mm != nil {
				p.OverallRating, _ = strconv.ParseFloat(mm[1], 64)
				p.ReviewCount, _ = strconv.Atoi(mm[2])
			}
		}
	}
	if len(p.AvailableSizes) == 0 {
		seen := map[string]bool{}
		for _, m := range sizeRe.FindAllStringSubmatch(string(body), -1) {
			s := strings.TrimSpace(m[1])
			if s != "" && !seen[s] {
				seen[s] = true
				p.AvailableSizes = append(p.AvailableSizes, s)
			}
		}
	}
	if p.Keywords == "" {
		if mk := doc.Find(`meta[name="keywords"]`).AttrOr("content", ""); mk != "" {
			p.Keywords = strings.TrimSpace(mk)
		}
	}
	if p.RecommendedRate == 0 {
		if mm := recRateRe.FindStringSubmatch(string(body)); mm != nil {
			p.RecommendedRate, _ = strconv.ParseFloat(mm[1], 64)
		}
	}
	if p.SubRating == (SubRatings{}) {
		p.SubRating = parseSubRatings(doc)
	}
	if len(p.DescItemized) == 0 || len(p.SpecialFunctions) == 0 {
		itemized, special := parseDescriptionSections(doc)
		if len(p.DescItemized) == 0 {
			p.DescItemized = itemized
		}
		p.SpecialFunctions = special
	}
	if p.SenseOfSize == "" {
		p.SenseOfSize = textOf(doc, `[data-testid*="size-feedback"], [data-testid*="sense-of-size"]`)
	}
	if p.DescTitle == "" {
		p.DescTitle = textOf(doc, `[data-testid*="description-title"], [data-testid*="product-description"] h2, [data-testid*="product-description"] h3`)
	}
	if len(p.RelatedProducts) == 0 {
		p.RelatedProducts = parseRelatedProducts(doc)
	}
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

// parseReviews extracts reviews from JSON-LD "review" entries.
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

// reviewsFromSlice maps embedded review objects (bazaarvoice-style or
// JSON-LD-style) to Review records.
func reviewsFromSlice(items []any) []Review {
	var out []Review
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		r := Review{
			Date:        firstNonEmpty(str(m, "date"), str(m, "submission_time"), str(m, "created_date"), str(m, "datePublished"), str(m, "dateCreated")),
			Title:       firstNonEmpty(str(m, "title"), str(m, "review_title"), str(m, "name")),
			Description: firstNonEmpty(str(m, "review_text"), str(m, "body"), str(m, "description"), str(m, "reviewBody")),
			ReviewerID:  firstNonEmpty(str(m, "display_name"), str(m, "nickname"), str(m, "user_id")),
		}
		r.Rating = num(m, "rating")
		if rr, ok := m["reviewRating"].(map[string]any); ok {
			r.Rating = num(rr, "ratingValue")
		}
		if r.ReviewerID == "" {
			if a, ok := m["author"].(map[string]any); ok {
				r.ReviewerID = firstNonEmpty(str(a, "name"), str(a, "@id"))
			} else {
				r.ReviewerID = str(m, "author")
			}
		}
		if rec, ok := m["recommendation"].(map[string]any); ok {
			r.Recommended = num(rec, "value") > 0
		} else if rec, ok := m["recommended"]; ok {
			if b, ok := rec.(bool); ok {
				r.Recommended = b
			}
		}
		r.Helpful = int(num(m, "helpful_votes"))
		if r.Helpful == 0 {
			r.Helpful = int(num(m, "total_helpful_votes"))
		}
		if r.Helpful == 0 {
			r.Helpful = int(num(m, "helpfulVoteCount"))
		}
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

// fetchSizeChart tries the size-chart JSON API first, then falls back to
// the size_chart_link HTML page table. Returns nil when neither works
// (e.g. WAF-blocked API); auxiliary failures never pause the run.
func (c *Client) fetchSizeChart(productNumber, sizeChartID string, doc *goquery.Document) *SizeChart {
	if sizeChartID == "" || strings.Contains(sizeChartID, "size-chart-NA") {
		sizeChartID = sizeChartIDFromLink(sizeChartLink(doc))
	}
	if sizeChartID != "" && !strings.Contains(sizeChartID, "size-chart-NA") {
		apiURL := fmt.Sprintf("https://www.adidas.jp/size-chart/api/size-chart/%s?locale=ja_JP&productId=%s", sizeChartID, productNumber)
		if body, err := c.getQuiet(apiURL); err == nil {
			if sc := parseSizeChartJSON(body); sc != nil {
				return sc
			}
		}
	}

	link := sizeChartLink(doc)
	if link == "" || strings.Contains(link, "size-chart-NA") {
		return nil
	}
	if !strings.HasPrefix(link, "http") {
		link = "https://www.adidas.jp" + link
	}
	if body, err := c.getQuiet(link); err == nil {
		return parseSizeChartTable(body)
	}
	return nil
}

// sizeChartIDFromLink extracts the size-chart id from a link such as
// https://www.adidas.jp/size-chart/size-chart-size-m_tops or the
// demandware form Page-Include?cid=size-chart-size-m_tops.
func sizeChartIDFromLink(link string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return ""
	}
	if cid := u.Query().Get("cid"); cid != "" {
		return cid
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

func sizeChartLink(doc *goquery.Document) string {
	href, _ := doc.Find(`a[href*="size-chart"], a[href*="Page-Include"]`).First().Attr("href")
	return strings.TrimSpace(href)
}

// getQuiet is Get without retry/cookie-expiry semantics: auxiliary
// fetches (size chart) must not pause the whole run.
func (c *Client) getQuiet(rawURL string) ([]byte, error) {
	c.throttle()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	setChromeHeaders(req)
	resp, err := c.newHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("GET %s: status %d", rawURL, resp.StatusCode)
	}
	// The WAF sometimes answers 200 with a small block page.
	if bytes.Contains(body, []byte("WAFfailoverassets")) {
		return nil, fmt.Errorf("GET %s: WAF block page", rawURL)
	}
	return body, nil
}

// parseSizeChartJSON parses the size-chart API response. Accepted shapes:
// {"columns":[...],"rows":[[...],...]} or the same nested under data/result.
func parseSizeChartJSON(body []byte) *SizeChart {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return nil
	}
	return sizeChartFromValue(v, 0)
}

func sizeChartFromValue(v any, depth int) *SizeChart {
	if depth > 4 {
		return nil
	}
	switch t := v.(type) {
	case map[string]any:
		cols, colsOK := t["columns"].([]any)
		rows, rowsOK := t["rows"].([]any)
		if colsOK && rowsOK && len(cols) > 0 && len(rows) > 0 {
			return buildSizeChart(cols, rows)
		}
		for _, key := range []string{"data", "result", "sizeChart", "size_chart", "content"} {
			if sc := sizeChartFromValue(t[key], depth+1); sc != nil {
				return sc
			}
		}
	case []any:
		for _, item := range t {
			if sc := sizeChartFromValue(item, depth+1); sc != nil {
				return sc
			}
		}
	}
	return nil
}

func buildSizeChart(cols, rows []any) *SizeChart {
	sc := &SizeChart{}
	for _, c := range cols {
		sc.Columns = append(sc.Columns, cellString(c))
	}
	for _, r := range rows {
		switch t := r.(type) {
		case []any:
			if len(t) == 0 {
				continue
			}
			row := SizeChartRow{Size: cellString(t[0])}
			for _, v := range t[1:] {
				row.Values = append(row.Values, cellString(v))
			}
			sc.Rows = append(sc.Rows, row)
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			row := SizeChartRow{}
			for _, k := range keys {
				v := cellString(t[k])
				if row.Size == "" && (strings.EqualFold(k, "size") || k == "サイズ") {
					row.Size = v
					continue
				}
				row.Values = append(row.Values, v)
			}
			if len(sc.Columns) == 0 {
				for i, k := range keys {
					if i < len(row.Values) || row.Size != "" {
						sc.Columns = append(sc.Columns, k)
					}
				}
			}
			sc.Rows = append(sc.Rows, row)
		}
	}
	if len(sc.Rows) == 0 {
		return nil
	}
	return sc
}

func cellString(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	case nil:
		return ""
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

// parseSizeChartTable extracts an ordered *SizeChart from the first table
// found: first column is the size, remaining columns keyed by header.
func parseSizeChartTable(body []byte) *SizeChart {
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
	sc := &SizeChart{Columns: raw[0]}
	for _, r := range raw[1:] {
		row := SizeChartRow{Size: r[0]}
		for _, cell := range r[1:] {
			row.Values = append(row.Values, cell)
		}
		sc.Rows = append(sc.Rows, row)
	}
	return sc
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

// firstMap returns v as a map when it is one, else nil.
func firstMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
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