package scraper

import "time"

// Product is one scraped adidas.jp product record.
type Product struct {
	ProductURL            string            `json:"product_url"`
	ProductNumber         string            `json:"product_number"`
	ProductName           string            `json:"product_name"`
	BreadcrumbCategory    string            `json:"breadcrumb_category"`
	Category              string            `json:"category"`
	Pricing               *Pricing          `json:"pricing"`
	ShippingReturnNotices []string          `json:"shipping_return_notices"`
	ImageURLs             []string          `json:"image_urls"`
	AvailableSizes        []string          `json:"available_sizes"`
	DescTitle             string            `json:"desc_title"`
	DescGeneral           string            `json:"desc_general"`
	DescItemized          []string          `json:"desc_itemized"`
	SpecialFunctions      []string          `json:"special_functions"`
	Keywords              string            `json:"keywords"`
	OverallRating         float64           `json:"overall_rating"`
	ReviewCount           int               `json:"review_count"`
	RecommendedRate       float64           `json:"recommended_rate"`
	SenseOfSize           string            `json:"sense_of_size"`
	SubRating             SubRatings        `json:"sub_rating"`
	SizeChart             []SizeChartRow    `json:"size_chart"`
	Reviews               []Review          `json:"reviews"`
	RelatedProducts       []RelatedProduct  `json:"related_products"`
	ScrapedAt             time.Time         `json:"scraped_at"`
}

type Pricing struct {
	Price         int    `json:"price"`
	Currency      string `json:"currency"`
	Availability  string `json:"availability"`
	OriginalPrice int    `json:"original_price,omitempty"`
	Discount      string `json:"discount,omitempty"`
}

type SubRatings struct {
	Fit      string `json:"fit,omitempty"`
	Length   string `json:"length,omitempty"`
	Material string `json:"material,omitempty"`
	Comfort  string `json:"comfort,omitempty"`
}

// SizeChartRow is one row of a size chart: {"size":"M","chest":"96",...}.
type SizeChartRow map[string]string

type Review struct {
	Date        string  `json:"date,omitempty"`
	Rating      float64 `json:"rating,omitempty"`
	Title       string  `json:"title,omitempty"`
	Description string  `json:"description,omitempty"`
	ReviewerID  string  `json:"reviewer_id,omitempty"`
	Recommended bool    `json:"recommended,omitempty"`
	Helpful     int     `json:"helpful,omitempty"`
	Badge       string  `json:"badge,omitempty"`
}

type RelatedProduct struct {
	Section string  `json:"section,omitempty"`
	Name    string  `json:"name,omitempty"`
	Price   int     `json:"price,omitempty"`
	SKU     string  `json:"sku,omitempty"`
	Image   string  `json:"image,omitempty"`
	URL     string  `json:"url,omitempty"`
	Badge   string  `json:"badge,omitempty"`
	Rating  float64 `json:"rating,omitempty"`
}