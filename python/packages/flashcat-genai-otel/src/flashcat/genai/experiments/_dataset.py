"""Datasets: pull from the platform, or push local records or a CSV file as a new dataset (contract §11)."""

from __future__ import annotations

import csv
import logging
from dataclasses import dataclass, field
from typing import Any, Iterable, Iterator, Mapping, Sequence

from ._client import Client, ExperimentError

logger = logging.getLogger("flashcat.genai.experiments")

PULL_PAGE = 500  # The platform caps a page at pull_page_max (default 1000) and pages consistently with its own cap.
UNITS = ("run", "span")


@dataclass
class Record:
    """One sample. item_key is the platform's stable ID, written on the experiment spans as flashcat.dataset.item_id."""

    item_key: str
    input: Any
    expected_output: Any = None
    metadata: dict = field(default_factory=dict)


@dataclass
class Dataset:
    id: int
    app: str
    name: str
    unit: str
    version: int
    records: list[Record] = field(default_factory=list)
    description: str = ""
    total: int = 0  # Samples in this version on the platform. records can hold fewer; 0 when unknown.

    def __len__(self) -> int:
        return len(self.records)

    def __iter__(self) -> Iterator[Record]:
        return iter(self.records)


def _resolve_app(app: str | None) -> str:
    """The application defaults to the SDK's service name; init() is called first when the script has not called it."""
    if app:
        return app
    from .. import _state, diagnostics, init  # noqa: PLC0415

    if not _state.get("initialized"):
        init()
    name = diagnostics().get("service_name")
    if not name or str(name).startswith("unknown_service"):
        raise ExperimentError("no application name: pass app= or set FLASHCAT_SERVICE_NAME / OTEL_SERVICE_NAME")
    return str(name)


def _record(item: Mapping[str, Any]) -> Record:
    meta = item.get("metadata")
    return Record(item_key=str(item.get("item_key") or ""), input=item.get("input"),
                  expected_output=item.get("expected_output"), metadata=dict(meta) if isinstance(meta, Mapping) else {})


def _pull(client: Client, app: str, name: str, version: int) -> Dataset:
    page, records, meta = 1, [], {}
    while True:
        dat = client.call("dataset/pull", {"app": app, "name": name, "version": version, "page": page, "limit": PULL_PAGE}) or {}
        meta = dat.get("dataset") or meta
        if not version:
            version = int(meta.get("version") or 0)  # Later pages read the version the first page returned.
        items = dat.get("items") or []
        records.extend(_record(it) for it in items if isinstance(it, Mapping))
        if not dat.get("has_more") or not items:
            break
        page += 1
    return Dataset(id=int(meta.get("id") or 0), app=str(meta.get("app") or app), name=str(meta.get("name") or name),
                   unit=str(meta.get("unit") or "run"), version=int(meta.get("version") or version), records=records,
                   description=str(meta.get("description") or ""), total=int(meta.get("items") or 0))


def pull_dataset(name: str, version: int | None = None, app: str | None = None) -> Dataset:
    """Pull a dataset by name from the platform. version None is the latest; app defaults to the SDK service name."""
    if not isinstance(name, str) or not name.strip():
        raise ValueError("pull_dataset needs the dataset name")
    if version is not None and (isinstance(version, bool) or not isinstance(version, int) or version < 1):
        raise ValueError("version must be None (latest) or a version number >= 1")
    client = Client.from_env()
    return _pull(client, _resolve_app(app), name.strip(), version or 0)


def create_dataset(name: str, records: Iterable[Mapping[str, Any] | Record], unit: str = "run", description: str = "",
                   app: str | None = None) -> Dataset:
    """Create a dataset on the platform from local records ({"input", "expected_output", "metadata"}) and return it.

    The platform assigns item keys and skips duplicates and oversized samples; the returned dataset is pulled back so
    its records carry their item keys.
    """
    if not isinstance(name, str) or not name.strip():
        raise ValueError("create_dataset needs a dataset name")
    if unit not in UNITS:
        raise ValueError("unit must be 'run' or 'span'")
    items = []
    for i, r in enumerate(records):
        if isinstance(r, Record):
            r = {"input": r.input, "expected_output": r.expected_output, "metadata": r.metadata}
        if not isinstance(r, Mapping) or r.get("input") is None:
            raise ValueError(f"records[{i}] needs an input")
        meta = r.get("metadata")
        items.append({"input": r["input"], "expected_output": r.get("expected_output"),
                      "metadata": dict(meta) if isinstance(meta, Mapping) else {}})
    if not items:
        raise ValueError("create_dataset needs at least one record")
    client = Client.from_env()
    app = _resolve_app(app)
    try:
        dat = client.call("dataset/create", {"app": app, "name": name.strip(), "description": description or "",
                                             "unit": unit, "items": items}) or {}
    except ExperimentError as e:
        if e.code != "already_exists":
            raise
        # Usually a retried create whose first attempt went through (the response timed out): use the dataset as it is.
        logger.warning("flashcat experiments: dataset %r already exists in %r; using its latest version", name.strip(), app)
        return _pull(client, app, name.strip(), 0)
    meta = dat.get("dataset") or {}
    skipped = {k: int(dat.get(k) or 0) for k in ("skipped_duplicate", "skipped_too_large")}
    if any(skipped.values()):
        logger.warning("flashcat experiments: dataset %r: %d added, %d duplicate(s) and %d oversized sample(s) skipped",
                       name, int(dat.get("added") or 0), skipped["skipped_duplicate"], skipped["skipped_too_large"])
    return _pull(client, str(meta.get("app") or app), str(meta.get("name") or name.strip()), int(meta.get("version") or 0))


def create_dataset_from_csv(name: str, csv_path: str, input_columns: Sequence[str],
                            expected_output_columns: Sequence[str] = (), metadata_columns: Sequence[str] = (),
                            unit: str = "run", description: str = "", app: str | None = None,
                            delimiter: str = ",", encoding: str = "utf-8-sig") -> Dataset:
    """Create a dataset from a CSV file with a header row.

    Each row's input is a dict of the input columns. The expected output is the cell itself with one expected column
    (an empty cell means no expected output) or a dict with several. metadata is a dict of the metadata columns.
    """
    if isinstance(input_columns, str) or not input_columns:
        raise ValueError("input_columns must be a non-empty list of column names")
    expected = [expected_output_columns] if isinstance(expected_output_columns, str) else list(expected_output_columns or ())
    meta_cols = [metadata_columns] if isinstance(metadata_columns, str) else list(metadata_columns or ())
    records = []
    with open(csv_path, newline="", encoding=encoding) as f:
        reader = csv.DictReader(f, delimiter=delimiter)
        header = reader.fieldnames or []
        missing = [c for c in [*input_columns, *expected, *meta_cols] if c not in header]
        if missing:
            raise ValueError(f"columns not in {csv_path}: {', '.join(missing)}")
        for row in reader:
            rec: dict[str, Any] = {"input": {c: row.get(c) or "" for c in input_columns}}
            if len(expected) == 1:
                rec["expected_output"] = row.get(expected[0]) or None
            elif expected:
                values = {c: row.get(c) or "" for c in expected}
                rec["expected_output"] = values if any(values.values()) else None
            rec["metadata"] = {c: row.get(c) or "" for c in meta_cols}
            records.append(rec)
    if not records:
        raise ValueError(f"{csv_path} has no data rows")
    return create_dataset(name, records, unit=unit, description=description, app=app)
