// Package experiments runs an application over a dataset kept on the Flashcat platform, on the developer's machine or
// in CI, and reports one result per sample (contract §11). The platform shows pass rates, each run's full trace and a
// sample-by-sample comparison of two experiments.
//
//	sdk, _ := flashcatgenai.Init(ctx) // the runner calls Init itself when nothing did
//	defer sdk.Shutdown(ctx)
//
//	ds, err := experiments.PullDataset(ctx, "order-regression")
//	task := func(ctx context.Context, input any, config map[string]any) (any, error) {
//		return myAgent(ctx, input.(map[string]any)["question"].(string)) // pass ctx down
//	}
//	exact := experiments.NewEvaluator("exact_match", func(ctx context.Context, input, output, expected any) (any, error) {
//		return reflect.DeepEqual(output, expected), nil
//	})
//	exp, err := experiments.New("retry-fix", task, ds,
//		experiments.WithEvaluators(exact, experiments.RemoteEvaluator("answer_relevance")),
//		experiments.WithConfig(map[string]any{"prompt": "v2"}))
//	results, err := exp.Run(ctx, experiments.WithMaxConcurrency(4))
//	fmt.Println(exp.URL())
//
// The runner needs FLASHCAT_PLATFORM_URL and FLASHCAT_USER_TOKEN (a personal token; FLASHCAT_USER_TOKEN_HEADER
// changes the header name) besides the usual FLASHCAT_ENDPOINT and FLASHCAT_API_KEY. It uses only the standard
// library and the SDK; the SDK package never imports it, so it is absent from programs that do not import it.
//
// # Traces
//
// Each record runs in an experiment span that is the root of a new trace, started from context.Background(), so the
// caller's span and session do not leak in. The span and every span started from the context the task receives carry
// flashcat.experiment.id and flashcat.dataset.item_id, which keep experiment runs out of production views, metrics and
// online evaluation. Marks travel in the ctx: a part of the application that does not pass ctx down creates spans that
// are not part of the run and count as production traffic, so pass ctx down and use a non-production
// FLASHCAT_ENVIRONMENT for experiments. The experiment span always records the sample input and the task output (masked
// like content); spans inside the task follow FLASHCAT_CAPTURE_CONTENT.
//
// # The application is a running service
//
// With WithMode(ModeLocal) or WithMode(ModeRemote) the task calls the application over the network and hands it the
// record's marks, which the service writes on its spans (contract §11.8). The platform then finds the record's runs by the
// marks:
//
//	task := func(ctx context.Context, input any, config map[string]any) (any, error) {
//		req, err := http.NewRequestWithContext(ctx, http.MethodPost, serviceURL, body(input))
//		if err != nil {
//			return nil, err
//		}
//		experiments.InjectHeaders(ctx, req.Header)
//		return answer(http.DefaultClient.Do(req))
//	}
//
// MarkFromContext gives the marks themselves, for a service that does not take them from the request headers.
//
// # Evaluators
//
// Local evaluators (NewEvaluator) run in the process after the experiment span ends. Platform evaluators
// (RemoteEvaluator) run on the platform: one that reads only the input, output and expected output is evaluated right
// away; one that reads the run's steps (tool calls, retrieved context) is deferred: the platform evaluates it once the
// run is stored, and Run waits for those results at the end, up to WithWaitTimeout (120 seconds by default). Results
// still missing then are pending with status reason wait_timeout ("not evaluated in time", not a failure); the platform
// keeps evaluating them and the experiment page fills them in.
package experiments
