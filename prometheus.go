package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const metricsContentType = "text/plain; version=0.0.4; charset=utf-8"

type metricsRequestRow struct {
	model   string
	path    string
	outcome string
	status  string
	count   int64
}

type metricsModelTotals struct {
	model      string
	count      int64
	durationMs int64
	input      sql.NullInt64
	output     sql.NullInt64
	cached     sql.NullInt64
}

func addNullInt64(dst *sql.NullInt64, src sql.NullInt64) {
	if !src.Valid {
		return
	}
	dst.Int64 += src.Int64
	dst.Valid = true
}

func promEscapeLabel(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func (a *App) authorizeMetrics(r *http.Request) bool {
	authHeaders := r.Header.Values("Authorization")
	if len(authHeaders) > 0 {
		if len(authHeaders) != 1 {
			return false
		}
		token, ok := strings.CutPrefix(authHeaders[0], "Bearer ")
		expected := os.Getenv("METRICS_TOKEN")
		if !ok || token == "" || expected == "" {
			return false
		}
		return subtle.ConstantTimeCompare([]byte(hash(token)), []byte(hash(expected))) == 1
	}
	if a.db == nil {
		return false
	}
	identity, err := a.authenticate(r)
	return err == nil && identity.Admin
}

func (a *App) metricsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		fail(w, http.StatusMethodNotAllowed, "GET or HEAD required")
		return
	}
	if !a.authorizeMetrics(r) {
		fail(w, http.StatusUnauthorized, "metrics access required")
		return
	}
	if a.db == nil {
		log.Print("metrics database unavailable")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "metrics unavailable\n")
		}
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if err := a.db.PingContext(ctx); err != nil {
		log.Print("metrics database unavailable")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "metrics unavailable\n")
		}
		return
	}

	reqRows, modelTotals, err := a.queryMetrics(ctx)
	if err != nil {
		log.Print("metrics database query failed")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "metrics unavailable\n")
		}
		return
	}

	var buf bytes.Buffer
	a.writeMetrics(&buf, reqRows, modelTotals)

	w.Header().Set("Content-Type", metricsContentType)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

func (a *App) queryMetrics(ctx context.Context) ([]metricsRequestRow, []metricsModelTotals, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT model, path, outcome, status, COUNT(*), COALESCE(SUM(duration_ms), 0), SUM(input_tokens), SUM(output_tokens), SUM(cached_tokens) FROM requests GROUP BY model, path, outcome, status`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var reqRows []metricsRequestRow
	byModel := map[string]*metricsModelTotals{}

	for rows.Next() {
		var (
			model      string
			path       string
			outcome    string
			status     int
			count      int64
			durationMs int64
			inTok      sql.NullInt64
			outTok     sql.NullInt64
			cachedTok  sql.NullInt64
		)
		if err := rows.Scan(&model, &path, &outcome, &status, &count, &durationMs, &inTok, &outTok, &cachedTok); err != nil {
			return nil, nil, err
		}
		reqRows = append(reqRows, metricsRequestRow{
			model:   model,
			path:    path,
			outcome: outcome,
			status:  strconv.Itoa(status),
			count:   count,
		})
		mt, ok := byModel[model]
		if !ok {
			mt = &metricsModelTotals{model: model}
			byModel[model] = mt
		}
		mt.count += count
		mt.durationMs += durationMs
		addNullInt64(&mt.input, inTok)
		addNullInt64(&mt.output, outTok)
		addNullInt64(&mt.cached, cachedTok)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	sort.Slice(reqRows, func(i, j int) bool {
		if reqRows[i].model != reqRows[j].model {
			return reqRows[i].model < reqRows[j].model
		}
		if reqRows[i].path != reqRows[j].path {
			return reqRows[i].path < reqRows[j].path
		}
		if reqRows[i].outcome != reqRows[j].outcome {
			return reqRows[i].outcome < reqRows[j].outcome
		}
		return reqRows[i].status < reqRows[j].status
	})

	modelTotals := make([]metricsModelTotals, 0, len(byModel))
	for _, mt := range byModel {
		modelTotals = append(modelTotals, *mt)
	}
	sort.Slice(modelTotals, func(i, j int) bool {
		return modelTotals[i].model < modelTotals[j].model
	})

	return reqRows, modelTotals, nil
}

func (a *App) writeMetrics(w *bytes.Buffer, reqRows []metricsRequestRow, modelTotals []metricsModelTotals) {
	// 1. model_meter_up
	w.WriteString("# HELP model_meter_up Whether Model Meter and its database are up.\n")
	w.WriteString("# TYPE model_meter_up gauge\n")
	w.WriteString("model_meter_up 1\n")

	// 2. model_meter_requests_total
	w.WriteString("\n# HELP model_meter_requests_total Total number of proxied requests.\n")
	w.WriteString("# TYPE model_meter_requests_total counter\n")
	for _, row := range reqRows {
		fmt.Fprintf(w, "model_meter_requests_total{model=\"%s\",path=\"%s\",outcome=\"%s\",status=\"%s\"} %d\n",
			promEscapeLabel(row.model),
			promEscapeLabel(row.path),
			promEscapeLabel(row.outcome),
			promEscapeLabel(row.status),
			row.count,
		)
	}

	// 3. model_meter_tokens_total
	w.WriteString("\n# HELP model_meter_tokens_total Total tokens reported by upstream responses.\n")
	w.WriteString("# TYPE model_meter_tokens_total counter\n")
	for _, mt := range modelTotals {
		escapedModel := promEscapeLabel(mt.model)
		for _, tok := range []struct {
			kind string
			val  sql.NullInt64
		}{
			{"cached", mt.cached},
			{"input", mt.input},
			{"output", mt.output},
		} {
			if tok.val.Valid && tok.val.Int64 > 0 {
				fmt.Fprintf(w, "model_meter_tokens_total{model=\"%s\",type=\"%s\"} %d\n",
					escapedModel, tok.kind, tok.val.Int64)
			}
		}
	}

	// 4. model_meter_request_duration_seconds
	w.WriteString("\n# HELP model_meter_request_duration_seconds Request duration in seconds.\n")
	w.WriteString("# TYPE model_meter_request_duration_seconds summary\n")
	for _, mt := range modelTotals {
		escapedModel := promEscapeLabel(mt.model)
		sumSeconds := float64(mt.durationMs) / 1000.0
		fmt.Fprintf(w, "model_meter_request_duration_seconds_sum{model=\"%s\"} %s\n",
			escapedModel, strconv.FormatFloat(sumSeconds, 'g', -1, 64))
		fmt.Fprintf(w, "model_meter_request_duration_seconds_count{model=\"%s\"} %d\n",
			escapedModel, mt.count)
	}

	// 5. model_meter_inflight_requests
	w.WriteString("\n# HELP model_meter_inflight_requests Current number of in-flight /v1/ proxy requests.\n")
	w.WriteString("# TYPE model_meter_inflight_requests gauge\n")
	fmt.Fprintf(w, "model_meter_inflight_requests %d\n", a.metricsInflight.Load())

	// 6. model_meter_dropped_records_total
	w.WriteString("\n# HELP model_meter_dropped_records_total Total number of dropped accounting records.\n")
	w.WriteString("# TYPE model_meter_dropped_records_total counter\n")
	fmt.Fprintf(w, "model_meter_dropped_records_total %d\n", a.dropped.Load())

	// 7. model_meter_queued_records
	w.WriteString("\n# HELP model_meter_queued_records Current number of queued accounting records.\n")
	w.WriteString("# TYPE model_meter_queued_records gauge\n")
	fmt.Fprintf(w, "model_meter_queued_records %d\n", len(a.records))
}
