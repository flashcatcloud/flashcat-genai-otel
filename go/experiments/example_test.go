package experiments_test

import (
	"context"
	"fmt"
	"log"
	"reflect"
	"time"

	flashcatgenai "github.com/flashcatcloud/flashcat-genai-otel/go"
	"github.com/flashcatcloud/flashcat-genai-otel/go/experiments"
)

// myAgent stands for the application's entry point.
func myAgent(ctx context.Context, question string) (string, error) {
	return "answer to " + question, nil
}

// An experiment script: pull a dataset, run the application on every sample, evaluate and report. It needs
// FLASHCAT_PLATFORM_URL and FLASHCAT_USER_TOKEN besides FLASHCAT_ENDPOINT and FLASHCAT_API_KEY.
func Example() {
	ctx := context.Background()
	sdk, _ := flashcatgenai.Init(ctx) // as the application does; the runner calls Init itself when nothing did
	defer sdk.Shutdown(ctx)

	ds, err := experiments.PullDataset(ctx, "order-regression") // options: experiments.WithVersion(3), experiments.WithApp("order-ops-agent")
	if err != nil {
		log.Fatal(err)
	}

	task := func(ctx context.Context, input any, config map[string]any) (any, error) { // pass ctx down: that is how the application's spans join the run
		return myAgent(ctx, input.(map[string]any)["question"].(string))
	}
	exact := experiments.NewEvaluator("exact_match", func(ctx context.Context, input, output, expected any) (any, error) {
		return reflect.DeepEqual(output, expected), nil // bool / number / string / map / experiments.EvaluationResult
	})

	exp, err := experiments.New("retry-fix", task, ds,
		experiments.WithEvaluators(exact, experiments.RemoteEvaluator("answer_relevance"), experiments.RemoteEvaluator("tool_selection")),
		experiments.WithSummaryEvaluators(experiments.NewSummaryEvaluator("overall", func(ctx context.Context, rows []experiments.Row) (any, error) { return 0.8, nil })),
		experiments.WithConfig(map[string]any{"prompt": "v2"}), experiments.WithDescription(""))
	if err != nil {
		log.Fatal(err)
	}
	results, err := exp.Run(ctx, experiments.WithMaxConcurrency(4), experiments.WithRuns(1), experiments.WithAbortOnError(false),
		experiments.WithSampleSize(0), experiments.WithWaitTimeout(120*time.Second))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(exp.URL())
	for _, r := range results.Rows {
		if r.Evaluations["exact_match"].Assessment == "fail" {
			fmt.Println("failed:", r.ItemKey, r.TraceID)
		}
	}
	fmt.Printf("waited %.1fs for deferred evaluators, %d not evaluated in time\n", results.WaitSeconds, results.Unevaluated)
}

// Create datasets from local records or a CSV file.
func ExampleCreateDataset() {
	ctx := context.Background()
	ds, err := experiments.CreateDataset(ctx, "name", []experiments.Record{{Input: map[string]any{"question": "…"}, ExpectedOutput: "…"}},
		experiments.WithUnit("run"), experiments.WithDescription(""))
	if err != nil {
		log.Fatal(err)
	}
	ds, err = experiments.CreateDatasetFromCSV(ctx, "name", "cases.csv", experiments.CSVColumns{Input: []string{"question"}, ExpectedOutput: []string{"answer"}})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ds.Name, ds.Version, len(ds.Records))
}
