package experiments

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	flashcatgenai "github.com/flashcatcloud/flashcat-genai-otel/go"
	"github.com/flashcatcloud/flashcat-genai-otel/go/internal/expctx"
)

// pullPage is the page size of dataset/pull. The platform caps a page at its pull_page_max setting and pages
// consistently with its own cap.
const pullPage = 500

// Dataset is a dataset version pulled from the platform.
type Dataset struct {
	ID          int64
	App         string
	Name        string
	Unit        string
	Version     int
	Records     []Record
	Description string
	Total       int // Samples in this version on the platform. Records can hold fewer; 0 when unknown.
}

// Record is one sample. ItemKey is the platform's stable ID, written on the experiment spans as flashcat.dataset.item_id.
// Input and ExpectedOutput hold decoded JSON (strings, float64 numbers, bools, []any, map[string]any); ExpectedOutput
// is nil when the sample has none.
type Record struct {
	ItemKey        string
	Input          any
	ExpectedOutput any
	Metadata       map[string]any
}

// CSVColumns names the CSV columns of CreateDatasetFromCSV. Each row's input is a map of the Input columns. The
// expected output is the cell itself with one ExpectedOutput column (an empty cell means none) or a map with several.
// Metadata is a map of the Metadata columns. Delimiter defaults to a comma.
type CSVColumns struct {
	Input          []string
	ExpectedOutput []string
	Metadata       []string
	Delimiter      rune
}

// currentSDK returns the SDK handle, calling flashcatgenai.Init once when the program has not.
func currentSDK(ctx context.Context) (*flashcatgenai.SDK, error) {
	if s, ok := expctx.SDK().(*flashcatgenai.SDK); ok && s != nil {
		return s, nil
	}
	s, err := flashcatgenai.Init(ctx)
	if err != nil {
		return nil, &Error{Code: "missing_config", Message: err.Error()}
	}
	return s, nil
}

// resolveApp returns app, or the SDK's service name when app is empty.
func resolveApp(ctx context.Context, app string) (string, error) {
	if app = strings.TrimSpace(app); app != "" {
		return app, nil
	}
	sdk, err := currentSDK(ctx)
	if err != nil {
		return "", err
	}
	name := sdk.Diagnostics().ServiceName
	if name == "" || strings.HasPrefix(name, "unknown_service") {
		return "", &Error{Code: "missing_config", Message: "no application name: pass experiments.WithApp or set " +
			"FLASHCAT_SERVICE_NAME / OTEL_SERVICE_NAME"}
	}
	return name, nil
}

type datasetMeta struct {
	ID          int64  `json:"id"`
	App         string `json:"app"`
	Name        string `json:"name"`
	Unit        string `json:"unit"`
	Version     int    `json:"version"`
	Items       int    `json:"items"`
	Description string `json:"description"`
}

type pulledItem struct {
	ItemKey        string         `json:"item_key"`
	Input          any            `json:"input"`
	ExpectedOutput any            `json:"expected_output"`
	Metadata       map[string]any `json:"metadata"`
}

func pull(ctx context.Context, c *client, app, name string, version int) (*Dataset, error) {
	var meta datasetMeta
	var records []Record
	for page := 1; ; page++ {
		var dat struct {
			Dataset *datasetMeta `json:"dataset"`
			Items   []pulledItem `json:"items"`
			HasMore bool         `json:"has_more"`
		}
		body := map[string]any{"app": app, "name": name, "version": version, "page": page, "limit": pullPage}
		if err := c.call(ctx, "dataset/pull", body, &dat, callOpts{}); err != nil {
			return nil, err
		}
		if dat.Dataset != nil {
			meta = *dat.Dataset
		}
		if version == 0 {
			version = meta.Version // Later pages read the version the first page returned.
		}
		for _, it := range dat.Items {
			md := it.Metadata
			if md == nil {
				md = map[string]any{}
			}
			records = append(records, Record{ItemKey: it.ItemKey, Input: it.Input, ExpectedOutput: it.ExpectedOutput, Metadata: md})
		}
		if !dat.HasMore || len(dat.Items) == 0 {
			break
		}
	}
	ds := &Dataset{ID: meta.ID, App: meta.App, Name: meta.Name, Unit: meta.Unit, Version: meta.Version, Records: records,
		Description: meta.Description, Total: meta.Items}
	if ds.App == "" {
		ds.App = app
	}
	if ds.Name == "" {
		ds.Name = name
	}
	if ds.Unit == "" {
		ds.Unit = "run"
	}
	if ds.Version == 0 {
		ds.Version = version
	}
	return ds, nil
}

// PullDataset pulls a dataset by name from the platform: the latest version, or the one given with WithVersion. The
// application defaults to the SDK's service name (WithApp overrides it); the SDK is initialized first when the
// program has not called flashcatgenai.Init.
func PullDataset(ctx context.Context, name string, opts ...Option) (*Dataset, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	o := resolveOptions(opts)
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("experiments: PullDataset needs the dataset name")
	}
	if o.version < 0 {
		return nil, errors.New("experiments: WithVersion takes 0 (latest) or a version number >= 1")
	}
	c, err := newClientFromEnv()
	if err != nil {
		return nil, err
	}
	app, err := resolveApp(ctx, o.app)
	if err != nil {
		return nil, err
	}
	return pull(ctx, c, app, name, o.version)
}

// CreateDataset creates a dataset on the platform from local records (Input, ExpectedOutput, Metadata; ItemKey is
// ignored) and returns it pulled back, so its records carry the item keys the platform assigned. The platform skips
// duplicate and oversized samples. When a dataset of that name already exists (typically a retried create whose first
// attempt went through), its latest version is pulled instead. Options: WithApp, WithUnit, WithDescription.
func CreateDataset(ctx context.Context, name string, records []Record, opts ...Option) (*Dataset, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	o := resolveOptions(opts)
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("experiments: CreateDataset needs a dataset name")
	}
	if o.unit != "run" && o.unit != "span" {
		return nil, errors.New(`experiments: WithUnit takes "run" or "span"`)
	}
	if len(records) == 0 {
		return nil, errors.New("experiments: CreateDataset needs at least one record")
	}
	items := make([]map[string]any, 0, len(records))
	for i, r := range records {
		if r.Input == nil {
			return nil, fmt.Errorf("experiments: records[%d] needs an input", i)
		}
		md := r.Metadata
		if md == nil {
			md = map[string]any{}
		}
		items = append(items, map[string]any{"input": r.Input, "expected_output": r.ExpectedOutput, "metadata": md})
	}
	c, err := newClientFromEnv()
	if err != nil {
		return nil, err
	}
	app, err := resolveApp(ctx, o.app)
	if err != nil {
		return nil, err
	}
	var dat struct {
		Dataset          *datasetMeta `json:"dataset"`
		Added            int          `json:"added"`
		SkippedDuplicate int          `json:"skipped_duplicate"`
		SkippedTooLarge  int          `json:"skipped_too_large"`
	}
	body := map[string]any{"app": app, "name": name, "description": o.description, "unit": o.unit, "items": items}
	if err := c.call(ctx, "dataset/create", body, &dat, callOpts{}); err != nil {
		var e *Error
		if !errors.As(err, &e) || e.Code != "already_exists" {
			return nil, err
		}
		slog.Warn(fmt.Sprintf("flashcat experiments: dataset %q already exists in %q; using its latest version", name, app))
		return pull(ctx, c, app, name, 0)
	}
	if dat.SkippedDuplicate > 0 || dat.SkippedTooLarge > 0 {
		slog.Warn(fmt.Sprintf("flashcat experiments: dataset %q: %d added, %d duplicate(s) and %d oversized sample(s) skipped",
			name, dat.Added, dat.SkippedDuplicate, dat.SkippedTooLarge))
	}
	pullApp, pullName, version := app, name, 0
	if dat.Dataset != nil {
		if dat.Dataset.App != "" {
			pullApp = dat.Dataset.App
		}
		if dat.Dataset.Name != "" {
			pullName = dat.Dataset.Name
		}
		version = dat.Dataset.Version
	}
	return pull(ctx, c, pullApp, pullName, version)
}

// CreateDatasetFromCSV creates a dataset from a CSV file with a header row (see CSVColumns) through CreateDataset.
// A UTF-8 byte order mark is skipped.
func CreateDatasetFromCSV(ctx context.Context, name, path string, cols CSVColumns, opts ...Option) (*Dataset, error) {
	if len(cols.Input) == 0 {
		return nil, errors.New("experiments: CSVColumns.Input needs at least one column name")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("experiments: %w", err)
	}
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	if cols.Delimiter != 0 {
		r.Comma = cols.Delimiter
	}
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("experiments: %s has no header row", path)
		}
		return nil, fmt.Errorf("experiments: %s: %w", path, err)
	}
	index := map[string]int{}
	for i, h := range header {
		if _, dup := index[h]; !dup {
			index[h] = i
		}
	}
	var missing []string
	for _, group := range [][]string{cols.Input, cols.ExpectedOutput, cols.Metadata} {
		for _, c := range group {
			if _, ok := index[c]; !ok {
				missing = append(missing, c)
			}
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("experiments: columns not in %s: %s", path, strings.Join(missing, ", "))
	}
	var records []Record
	for {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("experiments: %s: %w", path, err)
		}
		cell := func(c string) string {
			if i := index[c]; i < len(row) {
				return row[i]
			}
			return ""
		}
		group := func(names []string) map[string]any {
			m := make(map[string]any, len(names))
			for _, c := range names {
				m[c] = cell(c)
			}
			return m
		}
		rec := Record{Input: group(cols.Input), Metadata: group(cols.Metadata)}
		switch len(cols.ExpectedOutput) {
		case 0:
		case 1:
			if v := cell(cols.ExpectedOutput[0]); v != "" {
				rec.ExpectedOutput = v
			}
		default:
			m := group(cols.ExpectedOutput)
			for _, v := range m {
				if v != "" {
					rec.ExpectedOutput = m
					break
				}
			}
		}
		records = append(records, rec)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("experiments: %s has no data rows", path)
	}
	return CreateDataset(ctx, name, records, opts...)
}
