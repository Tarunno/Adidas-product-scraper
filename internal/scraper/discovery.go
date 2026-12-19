package scraper

import (
	"bytes"
	"fmt"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

const (
	menURL         = "https://www.adidas.jp/men"
	pageSize       = 48
	maxPagesPerCat = 120
	productLinkSel = `a[data-testid="product-card-image-link"]`
)

// DiscoverCategories extracts men's category page URLs from /men.
func (c *Client) DiscoverCategories() ([]string, error) {
	body, err := c.Get(menURL)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", menURL, err)
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", menURL, err)
	}
	seen := map[string]bool{}
	var cats []string
	doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		href, _ := s.Attr("href")
		h := normalizeCategoryHref(href)
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		cats = append(cats, h)
	})
	if len(cats) == 0 {
		return nil, fmt.Errorf("no category links found on %s (WAF challenge page?)", menURL)
	}
	return cats, nil
}

// normalizeCategoryHref keeps only absolute or root-relative /メンズ-* links
// and returns them in a fetchable (percent-encoded) form.
func normalizeCategoryHref(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	u, err := url.Parse(h)
	if err != nil {
		return ""
	}
	if u.Scheme == "" {
		// Root-relative ("/path") or protocol-relative ("//host/path") links
		// must be resolved against the site, or http.NewRequest fails with
		// "unsupported protocol scheme".
		base, err := url.Parse(menURL)
		if err != nil {
			return ""
		}
		u = base.ResolveReference(u)
	}
	decoded, err := url.PathUnescape(u.Path)
	if err != nil {
		return ""
	}
	if !strings.Contains(decoded, "/メンズ-") {
		return ""
	}
	u.Path = decoded
	u.RawPath = ""
	u.Fragment = ""
	u.RawQuery = ""
	return u.String()
}

// DiscoverProductURLs walks every category with ?start=N pagination and
// collects unique product URLs, capped at max.
func (c *Client) DiscoverProductURLs(max int) ([]string, error) {
	cats, err := c.DiscoverCategories()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var urls []string
	for _, cat := range cats {
		if len(urls) >= max {
			break
		}
		for page := 0; page < maxPagesPerCat; page++ {
			u := cat
			if page > 0 {
				u = fmt.Sprintf("%s?start=%d", cat, page*pageSize)
			}
			body, err := c.Get(u)
			if err != nil {
				return nil, err // includes ErrCookieExpired — runner pauses
			}
			links, err := productLinks(body)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", u, err)
			}
			if len(links) == 0 {
				break // end of pagination
			}
			for _, l := range links {
				if !seen[l] {
					seen[l] = true
					urls = append(urls, l)
					if len(urls) >= max {
						return urls, nil
					}
				}
			}
		}
	}
	return urls, nil
}

func productLinks(body []byte) ([]string, error) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	doc.Find(productLinkSel).Each(func(_ int, s *goquery.Selection) {
		href, _ := s.Attr("href")
		href = strings.TrimSpace(href)
		if href == "" || seen[href] {
			return
		}
		if !strings.Contains(href, ".html") {
			return
		}
		seen[href] = true
		out = append(out, href)
	})
	return out, nil
}