package experiments

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateDatasetFromCSV(t *testing.T) {
	clearEnv(t)
	fast(t)
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	t.Setenv(envPlatformURL, fp.url()+"/")
	dir := t.TempDir()
	path := filepath.Join(dir, "cases.csv")
	if err := os.WriteFile(path, []byte("\xef\xbb\xbfquestion,answer,region,unused\n我的包裹到哪了,已到达派送站点,east,1\nrefund?,,west\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ds, err := CreateDatasetFromCSV(ctx, "cases", path, CSVColumns{Input: []string{"question"}, ExpectedOutput: []string{"answer"},
		Metadata: []string{"region"}}, WithApp("order-ops-agent"), WithDescription("from csv"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fp.paths(), ",") != "dataset/create,dataset/pull" {
		t.Fatalf("paths %v", fp.paths())
	}
	jsonEq(t, fp.bodies("dataset/create")[0], `{"app": "order-ops-agent", "name": "cases", "description": "from csv", "unit": "run",
		"items": [{"input": {"question": "我的包裹到哪了"}, "expected_output": "已到达派送站点", "metadata": {"region": "east"}},
		          {"input": {"question": "refund?"}, "expected_output": null, "metadata": {"region": "west"}}]}`)
	if num64(fp.bodies("dataset/pull")[0]["version"]) != 1 {
		t.Fatal("pull must ask for the version create returned")
	}
	if ds.ID != 9 || ds.Name != "cases" || ds.Version != 1 || len(ds.Records) != 2 || ds.Records[0].ItemKey != "it_000000000a00" ||
		ds.Records[1].ExpectedOutput != nil || ds.Records[0].Input.(map[string]any)["question"] != "我的包裹到哪了" {
		t.Fatalf("dataset %+v", ds)
	}

	two := filepath.Join(dir, "two.csv")
	_ = os.WriteFile(two, []byte("q;a;b\nx;1;\n"), 0o600)
	if _, err := CreateDatasetFromCSV(ctx, "two", two, CSVColumns{Input: []string{"q"}, ExpectedOutput: []string{"a", "b"}, Delimiter: ';'},
		WithApp("order-ops-agent"), WithUnit("span")); err != nil {
		t.Fatal(err)
	}
	b := fp.bodies("dataset/create")[1]
	jsonEq(t, b["items"].([]any)[0].(map[string]any)["expected_output"], `{"a": "1", "b": ""}`)
	if b["unit"] != "span" {
		t.Fatalf("unit %v", b["unit"])
	}

	if _, err := CreateDatasetFromCSV(ctx, "bad", path, CSVColumns{Input: []string{"nope"}}, WithApp("order-ops-agent")); err == nil ||
		!strings.Contains(err.Error(), "nope") {
		t.Fatalf("missing column: %v", err)
	}
	if _, err := CreateDataset(ctx, "bad", []Record{{ExpectedOutput: "x"}}, WithApp("order-ops-agent")); err == nil ||
		!strings.Contains(err.Error(), "needs an input") {
		t.Fatalf("no input: %v", err)
	}
	if _, err := CreateDataset(ctx, "bad", []Record{{Input: "x"}}, WithApp("order-ops-agent"), WithUnit("trace")); err == nil {
		t.Fatal("bad unit accepted")
	}
	if n := strings.Count(strings.Join(fp.paths(), ","), "dataset/create"); n != 2 {
		t.Fatalf("create calls %d", n)
	}
}

func TestCreateDatasetAlreadyExistsPullsIt(t *testing.T) {
	clearEnv(t)
	fast(t)
	logs, _ := captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	fp.queueError("dataset/create", map[string]any{"code": "already_exists", "message": "dataset order-regression exists"})
	ds, err := CreateDataset(context.Background(), "order-regression", []Record{{Input: map[string]any{"question": "q1"}}}, WithApp("order-ops-agent"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fp.paths(), ",") != "dataset/create,dataset/pull" || num64(fp.bodies("dataset/pull")[0]["version"]) != 0 {
		t.Fatalf("paths %v", fp.paths())
	}
	if ds.ID != 3 || ds.Version != 3 || len(ds.Records) != 3 || !strings.Contains(logs.String(), "already exists") {
		t.Fatalf("dataset %+v", ds)
	}
	fp.queueError("dataset/create", map[string]any{"code": "forbidden", "message": "no write permission"})
	_, err = CreateDataset(context.Background(), "other", []Record{{Input: "x"}}, WithApp("order-ops-agent"))
	var e *Error
	if !errors.As(err, &e) || e.Code != "forbidden" {
		t.Fatalf("err %v", err)
	}
}

func TestPullDatasetVersionAndApp(t *testing.T) {
	useTracing(t) // The application defaults to the SDK's service name.
	captureOutput(t)
	fp := newFakePlatform(t)
	usePlatform(t, fp)
	ds, err := PullDataset(context.Background(), "order-regression", WithVersion(3))
	if err != nil {
		t.Fatal(err)
	}
	jsonEq(t, fp.bodies("dataset/pull")[0], `{"app": "order-ops-agent", "name": "order-regression", "version": 3, "page": 1, "limit": 500}`)
	if ds.App != "order-ops-agent" || ds.Records[0].Metadata == nil || ds.Records[0].ExpectedOutput != "a1" {
		t.Fatalf("dataset %+v", ds)
	}
	_, err = PullDataset(context.Background(), "order-regression", WithVersion(7), WithApp("other-app"))
	var e *Error
	if !errors.As(err, &e) || e.Code != "version_not_found" || fp.bodies("dataset/pull")[1]["app"] != "other-app" {
		t.Fatalf("err %v", err)
	}
	if _, err := PullDataset(context.Background(), "x", WithVersion(-1)); err == nil {
		t.Fatal("negative version accepted")
	}
}
