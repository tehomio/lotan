"""Resolve the selected persona using the same layered tier data as Shachar."""

import json
import re
import sys
import tomllib
from pathlib import Path


def merge(base, overlay):
    for key, value in overlay.items():
        if isinstance(value, dict) and isinstance(base.get(key), dict):
            merge(base[key], value)
        else:
            base[key] = value
    return base


def load(root, paths, validate=None):
    result = {}
    for name in paths:
        path = root / name
        try:
            with path.open("rb") as f:
                layer = tomllib.load(f)
        except FileNotFoundError:
            continue
        if validate:
            try:
                validate(name, layer)
            except ValueError as exc:
                raise ValueError(f"{name}: {exc}") from exc
        merge(result, layer)
    return result


def slug_effort(model):
    """Return the effort encoded by a suffixed agy model ID, or None."""
    for suffix in ("low", "medium", "high", "xhigh"):
        if model.endswith(f"-{suffix}"):
            return suffix
    return None


def validate_native_layer(filename, layer, tiers, personas):
    def table(value, path):
        if not isinstance(value, dict):
            raise ValueError(f"{path} must be a table")
        return value

    def name(value, path):
        if not isinstance(value, str) or not re.fullmatch(r"[a-z0-9][a-z0-9-]*", value):
            raise ValueError(f"{path} invalid name")

    def families(value, path):
        for family, pair in table(value, path).items():
            name(family, f"{path}.{family}")
            pair_table = table(pair, f"{path}.{family}")
            for key, field in pair_table.items():
                if key not in {"model", "effort"}:
                    raise ValueError(f"{path}.{family} unknown key {key!r}")
                if not isinstance(field, str):
                    raise ValueError(f"{path}.{family}.{key} must be a string")
            if "model" in pair_table and "effort" in pair_table:
                suffix = slug_effort(pair_table["model"])
                if suffix and pair_table["effort"] != suffix:
                    raise ValueError(
                        f"{path}.{family} effort {pair_table['effort']!r} "
                        f"conflicts with model suffix {suffix!r}"
                    )

    for section, value in layer.items():
        if section == "default_family":
            name(value, section)
        elif section == "named_agents" and filename in {".lotan/adapters/agy-tiers.toml", ".shachar/adapters/agy-tiers.toml"}:
            continue  # Rendered Markdown aliases, not explicit CLI bindings.
        elif section == "research":
            families(value, section)
        elif section in {"tiers", "personas"}:
            for key, entries in table(value, section).items():
                name(key, f"{section}.{key}")
                if key not in (tiers if section == "tiers" else personas):
                    raise ValueError(f"{section}.{key} unknown {section[:-1]}")
                families(entries, f"{section}.{key}")
        else:
            raise ValueError(f"unknown key {section!r}")


def main():
    root, persona = Path(sys.argv[1]), sys.argv[2]
    if not re.fullmatch(r"[a-z0-9]+(?:-[a-z0-9]+)*", persona):
        raise ValueError("invalid persona")
    # The checkout's core directory: .lotan/, or the legacy .shachar/ while it holds only that.
    core = ".shachar" if (root / ".shachar").exists() and not (root / ".lotan").exists() else ".lotan"
    # Repo-scope agy agents live under .agents/agy-agents; <core>/agy-agents is the legacy fallback.
    agy_agent = f"agy-{persona}.md"
    if not any((root / base / "agy-agents" / agy_agent).is_file() for base in (".agents", core)):
        raise ValueError(f"unknown agy persona: {persona}")
    ladder = load(root, [f"{core}/adapters/tiers.toml", ".agents/tiers.toml"])
    overlay = load(root, [".agents/overlay/overlay.toml"])
    personas = {**ladder.get("personas", {}), **overlay.get("personas", {})}
    native = load(
        root,
        [f"{core}/adapters/agy-tiers.toml", ".agents/agy-tiers.toml"],
        lambda filename, layer: validate_native_layer(
            filename, layer, ladder.get("tiers", {}), personas
        ),
    )
    entry = personas[persona]
    family = native["default_family"]
    explicit = native.get("personas", {}).get(persona, {}).get(family)
    binding = explicit or native["tiers"][entry["tier"]][family]
    model = binding["model"]
    if (
        not isinstance(model, str)
        or not model
        or model.lower() == "auto"
        or re.search(r"\s|[\x00-\x1f\x7f]", model)
    ):
        raise ValueError("invalid agy model")
    suffix = slug_effort(model)
    if suffix and binding["effort"] != suffix:
        raise ValueError(f"effort {binding['effort']!r} conflicts with model suffix {suffix!r}")
    if explicit:
        effort = binding["effort"]
    elif suffix:
        effort = suffix
    else:
        effort = entry.get("effort", binding["effort"])
    if effort not in ("low", "medium", "high", "xhigh", "max"):
        raise ValueError("invalid agy effort")
    print(json.dumps({"model": model, "effort": effort}))


if __name__ == "__main__":
    try:
        main()
    except (KeyError, ValueError, OSError, tomllib.TOMLDecodeError) as exc:
        print(f"agy tier resolution failed: {exc}", file=sys.stderr)
        sys.exit(1)
