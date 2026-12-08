#!/usr/bin/env python3
"""Render the teagramd log collector manifest from the reviewed files.

The output is one multi-document manifest: the namespace, identity and network
rules from collector.yaml, then the ConfigMap, then the DaemonSet. The ConfigMap
embeds the config files verbatim as YAML block scalars. The DaemonSet pod
template carries a SHA-256 of those files, so a config change rolls the pods.
kubectl applies documents in order, so the ConfigMap is written before the DaemonSet.
"""

import hashlib
import pathlib
import sys

SOURCE_DIR = pathlib.Path(__file__).resolve().parent
FILES = ("fluent-bit.conf", "parsers.conf")
PLACEHOLDER = "__CONFIG_SHA256__"
SEPARATOR = "\n---\n"


def configs() -> dict:
    texts = {}
    for name in FILES:
        text = (SOURCE_DIR / name).read_text(encoding="utf-8")
        if "\t" in text:
            raise SystemExit(f"{name} contains tabs; YAML block rendering needs spaces")
        texts[name] = text
    return texts


def configmap(texts: dict) -> str:
    lines = [
        "apiVersion: v1",
        "kind: ConfigMap",
        "metadata:",
        "  name: teagram-log-collector-config",
        "  namespace: teagram-log-collector",
        "  labels:",
        "    app.kubernetes.io/name: teagram-log-collector",
        "data:",
    ]
    for name, text in texts.items():
        lines.append(f"  {name}: |")
        for line in text.splitlines():
            lines.append(f"    {line}" if line else "")
    return "\n".join(lines) + "\n"


def render() -> str:
    texts = configs()
    digest = hashlib.sha256()
    for name, text in texts.items():
        digest.update(name.encode("utf-8") + b"\0" + text.encode("utf-8") + b"\0")
    base = (SOURCE_DIR / "collector.yaml").read_text(encoding="utf-8")
    if base.count(PLACEHOLDER) != 1:
        raise SystemExit("collector.yaml must contain the checksum placeholder exactly once")
    docs = base.replace(PLACEHOLDER, digest.hexdigest()).split(SEPARATOR)
    daemonset = [i for i, doc in enumerate(docs) if "\nkind: DaemonSet\n" in "\n" + doc + "\n"]
    if len(daemonset) != 1:
        raise SystemExit("collector.yaml must contain exactly one DaemonSet")
    docs.insert(daemonset[0], configmap(texts))
    return SEPARATOR.join(docs)


if __name__ == "__main__":
    sys.stdout.write(render())
