"""Weekly discovery: every catalog model is admitted, excluded or recorded as pending."""

from __future__ import annotations

import json
from pathlib import Path

import pytest
import yaml

try:
    from updater import __main__ as cli
    from updater import aliases, discover, merge, sources
except ImportError:  # pragma: no cover - Makefile runs pytest from updater/
    import sys

    sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
    from updater import __main__ as cli
    from updater import aliases, discover, merge, sources


TESTDATA = Path(__file__).with_name("testdata")
TODAY = "2026-12-22"
REAL_TIERS = Path(__file__).resolve().parents[1] / "table" / "tiers.yaml"


def md_entry(cost_in, cost_out, context=1_000_000, inputs=("text", "image"), outputs=("text",), open_weights=False):
    return {
        "modalities": {"input": list(inputs), "output": list(outputs)},
        "open_weights": open_weights,
        "limit": {"context": context},
        "cost": {"input": cost_in, "output": cost_out},
    }


def eee_doc(org, name, score, effort="max", stderr=1.0, date="2026-12-20"):
    return {
        "retrieved_timestamp": "1790152461.0",
        "source_metadata": {"additional_details": {"benchmark_updated": date}},
        "model_info": {"name": name, "id": f"{org}/{name}"},
        "evaluation_results": [
            {
                "evaluation_name": "vals_ai.terminal-bench-4.overall",
                "metric_config": {"metric_unit": "percent"},
                "score_details": {
                    "score": score,
                    "details": {"benchmark_updated": date, "reasoning_effort": effort},
                    "uncertainty": {"standard_error": {"value": stderr}},
                },
            }
        ],
    }


class World:
    """Offline catalog, models.dev and EEE datastore, keyed like the real endpoints."""

    def __init__(self, catalog, modelsdev=None, eee=None, eee_down=False):
        self.catalog = catalog
        self.modelsdev = modelsdev or {}
        self.eee = eee or {}  # (source, org, model_dir) -> document
        self.eee_down = eee_down
        self.calls = []

    def fetch(self, url, key=None):
        self.calls.append(url)
        if url.endswith("/v1/models"):
            return json.dumps({"data": self.catalog}).encode()
        if url == sources.MODELSDEV_URL:
            return json.dumps(self.modelsdev).encode()
        if url.startswith(sources.EEE_TREE):
            if self.eee_down:
                raise OSError("eee unavailable")
            parts = url[len(sources.EEE_TREE) :].strip("/").split("/")
            return json.dumps(self._tree(parts)).encode()
        if url.startswith(sources.EEE_RESOLVE):
            path = url[len(sources.EEE_RESOLVE) + 1 :]
            source, org, model_dir, _file = path.removeprefix("data/").split("/")
            return json.dumps(self.eee[(source, org, model_dir)]).encode()
        raise AssertionError(f"unexpected url {url}")

    def _tree(self, parts):
        keys = sorted(self.eee)
        if len(parts) == 1:
            orgs = sorted({org for source, org, _ in keys if source == parts[0]})
            return [{"type": "directory", "path": f"data/{parts[0]}/{org}"} for org in orgs]
        if len(parts) == 2:
            dirs = sorted({d for source, org, d in keys if (source, org) == tuple(parts)})
            return [{"type": "directory", "path": f"data/{parts[0]}/{parts[1]}/{d}"} for d in dirs]
        if tuple(parts) in set(keys):
            return [{"type": "file", "path": f"data/{'/'.join(parts)}/snapshot.json"}]
        return []


def run(tmp_path, monkeypatch, world, tiers=None, out=None, only="eee"):
    monkeypatch.setattr(cli, "fetch", world.fetch)
    monkeypatch.setattr(discover, "today", lambda: TODAY)
    tiers_path = tmp_path / "tiers.yaml"
    if not tiers_path.exists():
        tiers_path.write_text(
            yaml.safe_dump(
                tiers
                or {
                    "flash": ["glm-5.3-flash"],
                    "mid": [],
                    "top": [],
                    "exclude": {"claude-fable-*": "operator policy: Fable only when asked by name"},
                }
            )
        )
    out = out or tmp_path / "models.yaml"
    rc = cli.main(
        ["--catalog", "http://proxy.test", "--tiers", str(tiers_path), "--out", str(out), "--only", only]
    )
    assert rc == 0
    return yaml.safe_load(out.read_text())


def entry(model_id, owner):
    return {"id": model_id, "owned_by": owner, "object": "model"}


def test_next_opus_and_astra_versions_are_discovered_without_static_entries(tmp_path, monkeypatch):
    world = World(
        [entry("claude-opus-5-7", "anthropic"), entry("claude-opus-5-8", "anthropic"), entry("gpt-6.4-astra", "openai")],
        modelsdev={
            "anthropic": {"models": {"claude-opus-5-7": md_entry(5, 25), "claude-opus-5-8": md_entry(4, 20)}},
            "openai": {"models": {"gpt-6.4-astra": md_entry(9, 45, context=1_050_000)}},
            # a reseller with a different price must never be used for a first-party route
            "reseller": {"models": {"anthropic/claude-opus-5-7": md_entry(9, 99)}},
        },
        eee={
            ("vals-ai", "anthropic", "claude-opus-5-7"): eee_doc("anthropic", "claude-opus-5-7", 80.0),
            ("vals-ai", "openai", "gpt-6.4-astra"): eee_doc("openai", "gpt-6.4-astra", 70.0),
        },
    )
    table = run(tmp_path, monkeypatch, world)

    models = table["models"]
    assert {m: models[m]["tier"] for m in ("claude-opus-5-7", "claude-opus-5-8", "gpt-6.4-astra")} == {
        "claude-opus-5-7": "top",
        "claude-opus-5-8": "top",
        "gpt-6.4-astra": "top",
    }
    assert models["claude-opus-5-7"]["cost"] == {"input": 5, "output": 25}
    assert models["claude-opus-5-7"]["owner"] == "anthropic"
    new = models["claude-opus-5-7"]["scores"]["terminal-bench-4"][0]
    assert (new["value"], new["effort"]) == (80.0, "max")
    assert models["gpt-6.4-astra"]["scores"]["terminal-bench-4"][0]["value"] == 70.0
    # 5.8 has no published rows yet: it must not inherit the 5.7 score
    assert models["claude-opus-5-8"]["scores"] == {}


def test_unbenchmarked_family_is_admitted_as_unscored_and_marked_open(tmp_path, monkeypatch):
    world = World(
        [entry("zeta-9-fast", "orcarouter"), entry("omega-pro", "orcarouter"), entry("titan-ultra", "orcarouter")],
        modelsdev={
            "orcarouter": {
                "models": {
                    "zeta/zeta-9-fast": md_entry(0.1, 0.4, open_weights=True),
                    "omega/omega-pro": md_entry(2, 8),
                    "titan/titan-ultra": md_entry(20, 60),
                }
            }
        },
    )
    table = run(tmp_path, monkeypatch, world)
    models = table["models"]
    assert {m: models[m]["tier"] for m in models} == {
        "zeta-9-fast": "flash",
        "omega-pro": "mid",
        "titan-ultra": "top",
    }
    assert all(models[m]["scores"] == {} for m in models)
    assert models["zeta-9-fast"]["open"] is True
    assert "open" not in models["omega-pro"]
    assert models["zeta-9-fast"]["owner"] == "orcarouter"


def test_new_member_of_a_known_family_inherits_the_family_tier_not_the_price_band(tmp_path, monkeypatch):
    world = World(
        [entry("glm-9.9-flash", "orcarouter")],
        modelsdev={"orcarouter": {"models": {"z-ai/glm-9.9-flash": md_entry(10, 30)}}},
    )
    table = run(tmp_path, monkeypatch, world)
    assert table["models"]["glm-9.9-flash"]["tier"] == "flash"


def test_later_benchmark_promotes_an_unscored_model_without_losing_it(tmp_path, monkeypatch):
    catalog = [entry("claude-sonnet-5-7", "anthropic")]
    modelsdev = {"anthropic": {"models": {"claude-sonnet-5-7": md_entry(2, 10)}}}
    out = tmp_path / "models.yaml"
    first = run(tmp_path, monkeypatch, World(catalog, modelsdev), out=out)
    assert first["models"]["claude-sonnet-5-7"]["scores"] == {}

    published = {("vals-ai", "anthropic", "claude-sonnet-5-7"): eee_doc("anthropic", "claude-sonnet-5-7", 61.5)}
    second = run(tmp_path, monkeypatch, World(catalog, modelsdev, eee=published), out=out)
    assert second["models"]["claude-sonnet-5-7"]["scores"]["terminal-bench-4"][0]["value"] == 61.5

    # the source goes away again: the promoted score survives
    third = run(tmp_path, monkeypatch, World(catalog, modelsdev, eee_down=True), out=out)
    assert third["models"]["claude-sonnet-5-7"]["scores"]["terminal-bench-4"][0]["value"] == 61.5


def test_exclusions_aliases_nonchat_ambiguity_and_missing_metadata_are_recorded(tmp_path, monkeypatch):
    world = World(
        [
            entry("claude-fable-5-3", "anthropic"),
            entry("gpt-image-9", "openai"),
            entry("auto-router", "auto-router"),
            entry("performance", "auto-router"),
            entry("orcarouter/auto-cyber", "orcarouter"),
            entry("abliterated-x", "abliteration"),
            entry("mystery-1", "orcarouter"),
            entry("foo-1.5", "orcarouter"),
            entry("foo-1-5", "orcarouter"),
            entry("tts-1", "openai"),
            entry("claude-sonnet-5-7", "anthropic"),
        ],
        modelsdev={
            "anthropic": {
                "models": {
                    "claude-fable-5-3": md_entry(10, 50),
                    "claude-sonnet-5-7": md_entry(2, 10),
                }
            },
            "openai": {"models": {"tts-1": md_entry(1, 1, outputs=("audio",))}},
            "orcarouter": {"models": {"foo/foo-1.5": md_entry(1, 2), "foo/foo-1-5": md_entry(1, 2)}},
        },
    )
    table = run(tmp_path, monkeypatch, world)
    ledger = {k: (v["status"], v["reason"], v["since"]) for k, v in table["pending"].items()}
    assert ledger == {
        "claude-fable-5-3": ("excluded", "policy", TODAY),
        "gpt-image-9": ("excluded", "non-chat", TODAY),
        "tts-1": ("excluded", "non-chat", TODAY),
        "auto-router": ("excluded", "routing-alias", TODAY),
        "performance": ("excluded", "routing-alias", TODAY),
        "orcarouter/auto-cyber": ("excluded", "routing-alias", TODAY),
        "abliterated-x": ("excluded", "policy", TODAY),
        "mystery-1": ("pending", "insufficient-metadata", TODAY),
        "foo-1.5": ("pending", "ambiguous", TODAY),
        "foo-1-5": ("pending", "ambiguous", TODAY),
    }
    assert set(table["models"]) == {"claude-sonnet-5-7"}


def test_pending_since_is_kept_until_the_reason_changes(tmp_path, monkeypatch):
    out = tmp_path / "models.yaml"
    world = World(
        [entry("mystery-1", "orcarouter"), entry("claude-sonnet-5-7", "anthropic")],
        {"anthropic": {"models": {"claude-sonnet-5-7": md_entry(2, 10)}}},
    )
    run(tmp_path, monkeypatch, world, out=out)
    monkeypatch.setattr(discover, "today", lambda: "2026-12-29")
    monkeypatch.setattr(cli, "fetch", world.fetch)
    rc = cli.main(
        ["--catalog", "http://proxy.test", "--tiers", str(tmp_path / "tiers.yaml"), "--out", str(out), "--only", "eee"]
    )
    assert rc == 0
    again = yaml.safe_load(out.read_text())
    assert again["pending"]["mystery-1"]["since"] == TODAY


def test_every_catalog_model_is_accounted_for_exactly_once_on_the_real_catalog(tmp_path, monkeypatch):
    real = json.loads((TESTDATA / "catalog_prod_sanitized.json").read_text())["data"]
    ids = {item["id"] for item in real}
    assert len(ids) == len(real) == 70
    # almost no model data: every other id must still land in the ledger
    sparse = {"orcarouter": {"models": {"glm-5.3-flash": md_entry(0.15, 0.5)}}}
    table = run(tmp_path, monkeypatch, World(real, sparse))
    models, ledger = set(table["models"]), set(table.get("pending", {}))
    assert not models & ledger
    assert models | ledger == ids
    assert models == {"glm-5.3-flash"}
    assert {"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2"} <= ledger


def test_real_catalog_with_first_party_data_admits_chat_models_and_keeps_fable_manual(tmp_path, monkeypatch):
    real = json.loads((TESTDATA / "catalog_prod_sanitized.json").read_text())["data"]
    anthropic = {i["id"].replace(".", "-"): md_entry(4, 20) for i in real if i["owned_by"] == "anthropic"}
    openai = {i["id"]: md_entry(8, 40) for i in real if i["owned_by"] == "openai" and "image" not in i["id"]}
    world = World(real, {"anthropic": {"models": anthropic}, "openai": {"models": openai}})
    table = run(tmp_path, monkeypatch, world)
    for wanted in ("claude-opus-5-5", "gpt-6.3-astra", "claude-sonnet-5-6", "gpt-6.2-sol", "gpt-6.1-terra", "claude-opus-4.6"):
        assert wanted in table["models"], wanted
    assert table["models"]["claude-opus-5-5"]["tier"] == table["models"]["gpt-6.3-astra"]["tier"] == "top"
    assert not any(m.startswith("claude-fable-") for m in table["models"])
    assert all(m["owner"] in {"anthropic", "openai"} for m in table["models"].values())
    assert table["pending"]["claude-fable-5-2"]["reason"] == "policy"


def test_operator_policy_drops_opus_5_6_on_refresh_and_keeps_opus_5_5_top(tmp_path, monkeypatch):
    real = json.loads((TESTDATA / "catalog_prod_sanitized.json").read_text())["data"]
    catalog = real + [entry("claude-opus-5-7", "anthropic")]
    anthropic = {i["id"].replace(".", "-"): md_entry(4, 20) for i in catalog if i["owned_by"] == "anthropic"}
    world = World(catalog, {"anthropic": {"models": anthropic}})
    out = tmp_path / "models.yaml"
    before = run(tmp_path, monkeypatch, world, out=out)  # no policy yet: 5.6 is admitted
    assert before["models"]["claude-opus-5-6"]["tier"] == "top"

    (tmp_path / "tiers.yaml").write_text(REAL_TIERS.read_text())
    table = run(tmp_path, monkeypatch, world, out=out)

    assert "claude-opus-5-6" not in table["models"]
    assert table["pending"]["claude-opus-5-6"] == {
        "status": "excluded",
        "reason": "policy",
        "detail": "operator policy, use Opus 5.5 instead",
        "since": TODAY,
    }
    # the exclusion is exact: 5.5 stays, and a later Opus version is still admitted at the top
    assert table["models"]["claude-opus-5-5"]["tier"] == "top"
    assert table["models"]["claude-opus-5-7"]["tier"] == "top"


def test_source_outage_keeps_old_scores_and_still_admits_new_models(tmp_path, monkeypatch):
    out = tmp_path / "models.yaml"
    catalog = [entry("claude-opus-5-7", "anthropic")]
    modelsdev = {"anthropic": {"models": {"claude-opus-5-7": md_entry(4, 20), "claude-opus-5-8": md_entry(4, 20)}}}
    published = {("vals-ai", "anthropic", "claude-opus-5-7"): eee_doc("anthropic", "claude-opus-5-7", 77.0)}
    run(tmp_path, monkeypatch, World(catalog, modelsdev, eee=published), out=out)

    catalog.append(entry("claude-opus-5-8", "anthropic"))
    table = run(tmp_path, monkeypatch, World(catalog, modelsdev, eee_down=True), out=out)
    assert table["models"]["claude-opus-5-7"]["scores"]["terminal-bench-4"][0]["value"] == 77.0
    assert table["models"]["claude-opus-5-8"]["scores"] == {}
    assert table["models"]["claude-opus-5-8"]["tier"] == "top"


def test_modelsdev_prefers_the_owning_provider_and_needs_complete_data():
    world = World(
        [entry("claude-opus-5-9", "anthropic"), entry("claude-opus-6", "anthropic")],
        modelsdev={
            "anthropic": {
                "models": {
                    "claude-opus-5-9": md_entry(4, 20),
                    "claude-opus-6": md_entry(4, 20, context=0),
                }
            },
            "reseller": {"models": {"anthropic/claude-opus-5-9": md_entry(9, 99)}},
        },
    )
    aliases.use_dynamic({"claude-opus-5-9": "anthropic", "claude-opus-6": "anthropic"})
    try:
        caps, issues = sources.modelsdev_report(world.fetch, {"claude-opus-5-9", "claude-opus-6"})
    finally:
        aliases.use_dynamic(None)
    assert caps["claude-opus-5-9"]["cost"] == {"input": 4.0, "output": 20.0}
    assert "claude-opus-6" not in caps
    assert issues["claude-opus-6"][0] == "insufficient-metadata"


@pytest.mark.parametrize(
    ("label", "expected"),
    [
        ("claude-opus-5-6", ("claude-opus-5-6", None)),
        ("Claude Opus 5.6", ("claude-opus-5-6", None)),
        ("anthropic/claude-opus-5.6", ("claude-opus-5-6", None)),
        ("anthropic/claude-opus-5.6-20261221", ("claude-opus-5-6", None)),
        ("claude-opus-5-6_max", ("claude-opus-5-6", "max")),
        ("Claude Opus 5.6 (xHigh)", ("claude-opus-5-6", "xhigh")),
        ("claude-opus-5-6-high", ("claude-opus-5-6", "high")),
        ("claude-opus-5-7", None),  # not in this catalog
        ("claude-opus-5", None),  # an older version never matches a newer id
        ("openai/claude-opus-5-6", None),  # wrong supplier for a claude id
        ("Claude Opus 5.6 (High, Claude Code Harness)", None),
        ("qwen-3.8-max", ("qwen-3.8-max", None)),  # "max" is part of the name here
        ("qwen-3.8-max-high", ("qwen-3.8-max", "high")),
    ],
)
def test_dynamic_labels_match_one_exact_identity(label, expected):
    aliases.use_dynamic({"claude-opus-5-6": "anthropic", "qwen-3.8-max": "orcarouter"})
    try:
        assert aliases.dynamic_split(label) == expected
    finally:
        aliases.use_dynamic(None)


def test_dynamic_labels_never_resolve_when_two_catalog_ids_collide():
    aliases.use_dynamic({"foo-1.5": "x", "foo-1-5": "x"})
    try:
        assert aliases.dynamic_split("foo-1.5") is None
    finally:
        aliases.use_dynamic(None)


def test_static_ids_keep_their_curated_aliases_and_are_never_reached_dynamically():
    aliases.use_dynamic({"claude-opus-5-6": "anthropic"})
    try:
        assert aliases.resolve("epoch", "claude-opus-5") == "claude-opus-5"
        assert aliases.resolve("epoch", "gpt-6-luna") is None
        assert aliases.resolve("epoch", "claude-opus-5-6") == "claude-opus-5-6"
    finally:
        aliases.use_dynamic(None)


@pytest.mark.parametrize(
    ("model_id", "output_price", "expected"),
    [
        ("claude-opus-9", 1.0, ("top", "requested-family")),
        ("gpt-7.1-astra", 0.5, ("top", "requested-family")),
        ("glm-9-flash", 40.0, ("flash", "family")),
        ("gpt-6.2-sol", 10.0, ("top", "family")),
        ("gpt-6.1-terra", 5.0, ("mid", "family")),
        ("zeta-1", 1.0, ("flash", "price")),
        ("zeta-2", 1.01, ("mid", "price")),
        ("zeta-3", 15.0, ("mid", "price")),
        ("zeta-4", 15.01, ("top", "price")),
    ],
)
def test_tier_rule_for_new_models(model_id, output_price, expected):
    operator = {
        "glm-5.3-flash": "flash",
        "glm-5.3": "mid",
        "gpt-5.6-sol": "top",
        "gpt-6.1-sol": "top",
        "gpt-5.6-terra": "mid",
        "claude-opus-5": "top",
    }
    assert discover.assign_tier(model_id, output_price, operator) == expected


def test_tier_rule_uses_the_closest_family_version_and_flags_conflicts():
    operator = {"claude-sonnet-5": "mid", "claude-sonnet-5-5": "top"}
    assert discover.assign_tier("claude-sonnet-5-6", 10.0, operator) == ("top", "family")
    assert discover.assign_tier("claude-sonnet-5-2", 10.0, operator) == ("mid", "family")
    # older than every tiered version: the lowest tiered version decides
    assert discover.assign_tier("claude-sonnet-4-6", 10.0, operator) == ("mid", "family")
    tie = {"acme-2-pro": "mid", "acme-v2-pro": "top"}
    assert discover.assign_tier("acme-3-pro", 5.0, tie) == (None, "ambiguous-family")


def test_merge_carries_owner_open_flag_and_pending_through_a_round_trip(tmp_path):
    table = merge.merge(
        None,
        [],
        {"m"},
        {"m": "mid"},
        {"m": {"vision": True, "cost": {"input": 1, "output": 2}, "context_window": 9, "open": True}},
        owners={"m": "orcarouter"},
    )
    table.pending = {"x": {"status": "pending", "reason": "ambiguous", "detail": "two entries", "since": TODAY}}
    out = tmp_path / "models.yaml"
    merge.write_atomic(out, table)
    loaded = merge.load(out)
    assert loaded.models["m"].owner == "orcarouter" and loaded.models["m"].open is True
    assert loaded.pending["x"]["since"] == TODAY
    with pytest.raises(merge.ValidationError):
        merge.validate({"benchmarks": {}, "models": {"m": {"tier": "mid", "owner": 3}}})
