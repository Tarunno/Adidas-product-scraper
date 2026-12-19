// Package server exposes the dashboard: embedded UI plus the scrape API
// (start, progress, products, CSV export, new-cookie submission).
package server

import (
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"

	"adidas-crawler/internal/scraper"
	"adidas-crawler/internal/store"
)

//go:embed index.html
var indexHTML []byte

type Server struct {
	runner *scraper.Runner
	store  *store.Store
}

func New(runner *scraper.Runner, st *store.Store) *Server {
	return &Server{runner: runner, store: st}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /api/scrap", s.handleScrap)
	mux.HandleFunc("POST /api/cookie", s.handleCookie)
	mux.HandleFunc("GET /api/progress", s.handleProgress)
	mux.HandleFunc("GET /api/products", s.handleProducts)
	mux.HandleFunc("GET /api/export.csv", s.handleExportCSV)
	return mux
}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

func (s *Server) handleScrap(w http.ResponseWriter, _ *http.Request) {
	if err := s.runner.Start(); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}

func (s *Server) handleCookie(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Cookie string `json:"cookie"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Cookie == "" {
		writeError(w, http.StatusUnprocessableEntity, "cookie is empty")
		return
	}
	resumed := s.runner.SetCookie(req.Cookie)
	slog.Info("cookie updated", "resumed", resumed)
	writeJSON(w, http.StatusOK, map[string]any{"saved": true, "resumed": resumed})
}

func (s *Server) handleProgress(w http.ResponseWriter, _ *http.Request) {
	st := s.runner.StateSnapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"state":          st.Phase,
		"running":        s.runner.IsRunning(),
		"discovered":     len(st.DiscoveredURLs),
		"fetched":        st.NextIndex,
		"parsed":         st.Parsed,
		"failed":         st.Failed,
		"total":          scraper.MaxProducts,
		"last_error":     st.LastError,
		"cookie_expired": st.Phase == scraper.PhaseCookieExpired,
		"has_cookie":     st.Cookie != "",
		"updated_at":     st.UpdatedAt,
	})
}

func (s *Server) handleProducts(w http.ResponseWriter, r *http.Request) {
	products, err := s.store.ListProducts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list products: "+err.Error())
		return
	}
	if products == nil {
		products = []scraper.Product{}
	}
	writeJSON(w, http.StatusOK, products)
}

var csvHeader = []string{
	"product_url", "product_number", "product_name", "breadcrumb_category",
	"category", "pricing", "shipping_return_notices", "image_urls",
	"available_sizes", "desc_title", "desc_general", "desc_itemized",
	"special_functions", "keywords", "overall_rating", "review_count",
	"recommended_rate", "sense_of_size", "sub_rating_fit", "sub_rating_length",
	"sub_rating_material", "sub_rating_comfort", "size_chart", "reviews",
	"related_products",
}

func (s *Server) handleExportCSV(w http.ResponseWriter, r *http.Request) {
	products, err := s.store.ListProducts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list products: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="adidas_products.csv"`)
	cw := csv.NewWriter(w)
	if err := cw.Write(csvHeader); err != nil {
		slog.Error("csv header", "err", err)
		return
	}
	for _, p := range products {
		row := []string{
			p.ProductURL,
			p.ProductNumber,
			p.ProductName,
			p.BreadcrumbCategory,
			p.Category,
			jsonCell(p.Pricing),
			jsonCell(p.ShippingReturnNotices),
			jsonCell(p.ImageURLs),
			jsonCell(p.AvailableSizes),
			p.DescTitle,
			p.DescGeneral,
			jsonCell(p.DescItemized),
			jsonCell(p.SpecialFunctions),
			p.Keywords,
			strconv.FormatFloat(p.OverallRating, 'f', -1, 64),
			strconv.Itoa(p.ReviewCount),
			strconv.FormatFloat(p.RecommendedRate, 'f', -1, 64),
			p.SenseOfSize,
			p.SubRating.Fit,
			p.SubRating.Length,
			p.SubRating.Material,
			p.SubRating.Comfort,
			jsonCell(p.SizeChart),
			jsonCell(p.Reviews),
			jsonCell(p.RelatedProducts),
		}
		if err := cw.Write(row); err != nil {
			slog.Error("csv row", "err", err)
			return
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		slog.Error("csv flush", "err", err)
	}
}

// jsonCell serializes a structured field as a JSON string for a CSV cell;
// empty values become empty cells.
func jsonCell(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case []string:
		if len(t) == 0 {
			return ""
		}
	case map[string]any:
		if len(t) == 0 {
			return ""
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": message}})
}