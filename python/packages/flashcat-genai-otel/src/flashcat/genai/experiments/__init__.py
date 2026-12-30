"""Experiment runner: run your application over a platform dataset and report the results (contract §11).

    from flashcat import genai
    from flashcat.genai import experiments as fx

    genai.init()
    ds = fx.pull_dataset("order-regression")

    def task(input_data, config):
        return my_agent(input_data["question"])

    def exact_match(input_data, output_data, expected_output):
        return output_data == expected_output

    exp = fx.experiment(name="retry-fix", task=task, dataset=ds,
                        evaluators=[exact_match, fx.RemoteEvaluator("answer_relevance")], config={"prompt": "v2"})
    results = exp.run(jobs=4)
    print(exp.url)

When the application is a running service, pass mode="local" or mode="remote" and send mark_headers() with the request, so
the service's spans become part of the record (contract §11.9):

    def task(input_data, config):
        return requests.post(url, json=input_data, headers=fx.mark_headers()).json()["answer"]

Needs FLASHCAT_PLATFORM_URL and FLASHCAT_USER_TOKEN (a personal token) besides the usual FLASHCAT_ENDPOINT and
FLASHCAT_API_KEY. Standard library only; the main package never imports this module, so applications in production
are unaffected by it.
"""

from ._client import ExperimentError
from ._dataset import Dataset, Record, create_dataset, create_dataset_from_csv, pull_dataset
from ._evaluators import EvaluationResult, RemoteEvaluator, evaluator
from ._mark import Mark, current_mark, mark_headers
from ._runner import Experiment, ExperimentResults, Row, experiment

__all__ = [
    "pull_dataset",
    "create_dataset",
    "create_dataset_from_csv",
    "experiment",
    "current_mark",
    "mark_headers",
    "Mark",
    "evaluator",
    "RemoteEvaluator",
    "EvaluationResult",
    "Dataset",
    "Record",
    "Experiment",
    "ExperimentResults",
    "Row",
    "ExperimentError",
]
