package experiments

import "time"

// Option configures PullDataset, CreateDataset, CreateDatasetFromCSV, New and (*Experiment).Run. Each function reads
// the options that apply to it and ignores the others, so WithDescription works for both datasets and experiments.
type Option func(*options)

type options struct {
	// Datasets.
	version int
	app     string
	unit    string
	// Datasets and experiments.
	description string
	// Experiments.
	evaluators []Evaluator
	summary    []SummaryEvaluator
	config     map[string]any
	mode       string
	batch      string
	baseline   bool
	declared   Declared
	rule       string
	// Runs.
	concurrency  int
	runs         int
	abortOnError bool
	sampleSize   int
	waitTimeout  time.Duration
}

const defaultWaitTimeout = 120 * time.Second

func resolveOptions(opts []Option) *options {
	o := &options{unit: "run", concurrency: 1, runs: 1, waitTimeout: defaultWaitTimeout}
	for _, fn := range opts {
		if fn != nil {
			fn(o)
		}
	}
	return o
}

// WithVersion pulls a given dataset version; 0 (the default) is the latest. PullDataset only.
func WithVersion(v int) Option { return func(o *options) { o.version = v } }

// WithApp names the application the dataset belongs to. The default is the SDK's service name.
func WithApp(app string) Option { return func(o *options) { o.app = app } }

// WithUnit sets the unit of a new dataset: "run" (the default) or "span".
func WithUnit(unit string) Option { return func(o *options) { o.unit = unit } }

// WithDescription sets the description of a new dataset or of an experiment.
func WithDescription(d string) Option { return func(o *options) { o.description = d } }

// WithEvaluators adds evaluators to an experiment: local ones from NewEvaluator and platform ones from RemoteEvaluator.
func WithEvaluators(evs ...Evaluator) Option {
	return func(o *options) { o.evaluators = append(o.evaluators, evs...) }
}

// WithSummaryEvaluators adds evaluators that run once over all rows after the records are done.
func WithSummaryEvaluators(evs ...SummaryEvaluator) Option {
	return func(o *options) { o.summary = append(o.summary, evs...) }
}

// WithConfig records what this experiment changed (any JSON object up to 16 KB). The task receives it as config.
func WithConfig(cfg map[string]any) Option { return func(o *options) { o.config = cfg } }

// WithMode says where the application runs: ModeInproc (the default), ModeLocal or ModeRemote. With the last two the task
// calls a service and hands it the record's marks with InjectHeaders or MarkFromContext; the platform then finds the
// record's runs by the marks instead of the experiment span's trace (contract §11.9).
func WithMode(mode string) Option { return func(o *options) { o.mode = mode } }

// WithBatch names the experiments that are run together to be compared, such as a baseline and its candidates.
func WithBatch(batch string) Option { return func(o *options) { o.batch = batch } }

// WithBaseline makes this experiment the one the others of its batch are compared with. It needs WithBatch, and a batch
// has one baseline.
func WithBaseline(baseline bool) Option { return func(o *options) { o.baseline = baseline } }

// Declared holds the versions under test. The platform checks the ones given against the runs.
type Declared struct {
	ServiceVersion string `json:"service_version,omitempty"`
	PromptVersion  string `json:"prompt_version,omitempty"`
	Model          string `json:"model,omitempty"`
}

// WithDeclared records the versions under test.
func WithDeclared(d Declared) Option { return func(o *options) { o.declared = d } }

// WithRule records the decision rule, set before the results are known: which change counts as better.
func WithRule(rule string) Option { return func(o *options) { o.rule = rule } }

// WithMaxConcurrency runs up to n records at the same time (default 1).
func WithMaxConcurrency(n int) Option { return func(o *options) { o.concurrency = n } }

// WithRuns runs every sample n times (1 to 20, default 1).
func WithRuns(n int) Option { return func(o *options) { o.runs = n } }

// WithAbortOnError stops the run at the first task error, finishes the experiment as failed and returns the error.
// By default a task error is recorded and the run goes on.
func WithAbortOnError(abort bool) Option { return func(o *options) { o.abortOnError = abort } }

// WithSampleSize runs only the first n samples, for a trial run; 0 (the default) runs all of them.
func WithSampleSize(n int) Option { return func(o *options) { o.sampleSize = n } }

// WithWaitTimeout sets how long the run waits at the end for deferred platform evaluators (default 120 seconds;
// 0 does not wait). Results still missing then are reported as pending with status reason wait_timeout.
func WithWaitTimeout(d time.Duration) Option { return func(o *options) { o.waitTimeout = d } }
