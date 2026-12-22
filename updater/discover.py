"""Weekly discovery: every catalog model is admitted, excluded or recorded as pending.

Rules, in order, for a catalog model:

1. An ``exclude`` entry of ``tiers.yaml`` (exact id, or a prefix ending in ``*``) or an
   ``abliterated-`` id is a policy exclusion.
2. Routing aliases (owned by ``auto-router``, ``auto``/``auto-*`` ids, ``codex-auto-review``)
   and non-chat ids (image, speech, embedding...) are excluded.
3. Two ids that differ only in punctuation are ambiguous and wait.
4. Without complete models.dev data (cost, input modalities, context window) from the
   provider that owns the id, the model waits as ``insufficient-metadata``. models.dev
   output without text marks it non-chat.
5. Otherwise it is admitted. The tier is the operator's entry, else (new models) see
   ``assign_tier``. An admitted model keeps its tier on later runs.

Benchmarks are not required: a model without scores is admitted and the plugin uses it
only as a reserve.
"""

from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime, timezone
import re
from typing import Any, Mapping

try:
    from . import aliases, merge
except ImportError:  # pragma: no cover - supports ``cd updater`` invocation
    import aliases  # type: ignore
    import merge  # type: ignore


NONCHAT_TOKENS = frozenset(
    {"image", "images", "embedding", "embeddings", "embed", "tts", "whisper", "transcribe",
     "transcription", "moderation", "rerank", "reranker", "imagen", "dall", "sora", "speech"}
)
REQUESTED_FAMILIES = (re.compile(r"^claude-opus-"), re.compile(r"^gpt-.*-astra$"))
# Output price per 1M tokens that bounds the flash and mid tiers of a model from a new family.
FLASH_MAX_OUTPUT = 1.0
MID_MAX_OUTPUT = 15.0
EXCLUDED_REASONS = frozenset({"policy", "non-chat", "routing-alias"})


def today() -> str:
    return datetime.now(timezone.utc).date().isoformat()


def _tokens(model_id: str) -> list[str]:
    return [token for token in re.split(r"[-._/ ]+", model_id.lower()) if token]


def family(model_id: str) -> str:
    """The id without its version tokens: ``gpt-6.1-sol`` -> ``gpt-sol``."""
    return "-".join(t for t in _tokens(model_id) if not re.fullmatch(r"v?\d+|[a-z]\d+", t))


def version(model_id: str) -> tuple[int, ...]:
    return tuple(int(number) for token in _tokens(model_id) for number in re.findall(r"\d+", token))


def assign_tier(
    model_id: str, output_price: float, operator_tiers: Mapping[str, str]
) -> tuple[str | None, str]:
    """Tier of a model the operator did not list, and the rule that decided it."""
    if any(pattern.match(model_id) for pattern in REQUESTED_FAMILIES):
        return "top", "requested-family"
    kin = [(version(other), tier) for other, tier in operator_tiers.items() if family(other) == family(model_id)]
    if kin:
        # The closest tiered version at or below the model's own; for a model older than
        # every tiered one, the lowest tiered version.
        below = [found for found, _ in kin if found <= version(model_id)]
        nearest = max(below) if below else min(found for found, _ in kin)
        tiers = {tier for found, tier in kin if found == nearest}
        return (next(iter(tiers)), "family") if len(tiers) == 1 else (None, "ambiguous-family")
    if output_price <= FLASH_MAX_OUTPUT:
        return "flash", "price"
    return ("mid" if output_price <= MID_MAX_OUTPUT else "top"), "price"


def _excluded_by(model_id: str, excludes: Mapping[str, str]) -> str | None:
    for pattern, reason in excludes.items():
        if model_id == pattern or (pattern.endswith("*") and model_id.startswith(pattern[:-1])):
            return reason
    return None


def screen(model_id: str, owner: str, excludes: Mapping[str, str]) -> tuple[str, str] | None:
    """Exclusions that need nothing but the id and its owner: (reason, detail)."""
    operator = _excluded_by(model_id, excludes)
    if operator is not None:
        return "policy", operator
    last = model_id.rsplit("/", 1)[-1]
    if (
        owner == "auto-router"
        or last == "auto"
        or last.startswith("auto-")
        or model_id in merge.EXCLUDED_IDS
    ):
        return "routing-alias", "routes to other models"
    if model_id.startswith("abliterated-"):
        return "policy", "abliterated models are never routed"
    if NONCHAT_TOKENS & set(_tokens(model_id)):
        return "non-chat", "not a chat model by name"
    return None


@dataclass
class Plan:
    ledger: dict[str, tuple[str, str, str]]  # id -> (reason, detail) settled before any source is read
    candidates: dict[str, str]  # id -> owner, every other catalog id

    def dynamic(self) -> dict[str, str]:
        """Candidates without curated aliases, matched to sources by exact identity."""
        return {m: o for m, o in self.candidates.items() if m not in aliases.CATALOG_IDS}


def plan(entries: Mapping[str, str], excludes: Mapping[str, str]) -> Plan:
    ledger: dict[str, tuple[str, str, str]] = {}
    candidates: dict[str, str] = {}
    for model_id, owner in sorted(entries.items()):
        verdict = screen(model_id, owner, excludes)
        if verdict is None:
            candidates[model_id] = owner
        else:
            ledger[model_id] = (verdict[0], verdict[1], "")
    by_canon: dict[str, list[str]] = {}
    for model_id in candidates:
        by_canon.setdefault(aliases.canonical(model_id), []).append(model_id)
    for ids in by_canon.values():
        if len(ids) > 1:
            for model_id in ids:
                others = ", ".join(sorted(set(ids) - {model_id}))
                ledger[model_id] = ("ambiguous", f"same name as {others} once punctuation is ignored", "")
                del candidates[model_id]
    return Plan(ledger, candidates)


def finish(
    settled: Plan,
    operator_tiers: Mapping[str, str],
    caps: Mapping[str, Any],
    issues: Mapping[str, tuple[str, str]],
    old: merge.Table | None,
) -> tuple[dict[str, str], dict[str, dict[str, str]]]:
    """The tiers of the admitted models and the ledger of every other catalog id."""
    old_tiers = {m: model.tier for m, model in old.models.items()} if old else {}
    reasons: dict[str, tuple[str, str]] = {m: (r, d) for m, (r, d, _) in settled.ledger.items()}
    tiers: dict[str, str] = {}
    for model_id in settled.candidates:
        capability = caps.get(model_id)
        # No capability and no issue means the source was silent: keep what the last table knew.
        if capability is None and not (model_id in old_tiers and model_id not in issues):
            reasons[model_id] = issues.get(model_id, ("insufficient-metadata", "no complete models.dev data"))
        elif model_id in operator_tiers:
            tiers[model_id] = operator_tiers[model_id]
        elif model_id in old_tiers:
            tiers[model_id] = old_tiers[model_id]
        else:
            tier, rule = assign_tier(model_id, capability["cost"]["output"], operator_tiers)
            if tier is None:
                reasons[model_id] = ("ambiguous", f"the newest models of its family sit in different tiers ({rule})")
            else:
                tiers[model_id] = tier
    previous = old.pending if old else {}
    stamp = today()
    ledger = {}
    for model_id, (reason, detail) in sorted(reasons.items()):
        status = "excluded" if reason in EXCLUDED_REASONS else "pending"
        kept = previous.get(model_id, {})
        since = kept.get("since") if kept.get("reason") == reason and kept.get("since") else stamp
        ledger[model_id] = {"status": status, "reason": reason, "detail": detail, "since": since}
    return tiers, ledger


def reconcile(
    table: merge.Table, catalog_ids: set[str], ledger: dict[str, dict[str, str]], previous: Mapping[str, Any]
) -> None:
    """Every catalog id ends in the table or in the ledger, never in both."""
    stamp = today()
    for model_id in sorted(catalog_ids):
        if model_id in table.models:
            ledger.pop(model_id, None)
        elif model_id not in ledger:
            kept = previous.get(model_id, {})
            since = kept.get("since") if kept.get("reason") == "insufficient-metadata" else None
            ledger[model_id] = {
                "status": "pending",
                "reason": "insufficient-metadata",
                "detail": "capability data was incomplete when the table was written",
                "since": since or stamp,
            }
    table.pending = {m: ledger[m] for m in sorted(ledger) if m in catalog_ids}
