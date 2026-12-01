import json
import re
import sys
from typing import Any


ARTIFACT_NAME = re.compile(
    r"mips-smoke-results-(?P<run_id>[0-9]+)-(?P<attempt>[1-9][0-9]*)\Z"
)


def select_artifact_name(payload: Any, run_id: str) -> str:
    if not re.fullmatch(r"[0-9]+", run_id):
        raise ValueError(f"invalid workflow run ID: {run_id!r}")

    if isinstance(payload, list):
        pages = payload
    elif isinstance(payload, dict):
        pages = [payload]
    else:
        raise ValueError("artifact response must be an object or paginated object list")

    candidates: list[tuple[int, str]] = []
    for page in pages:
        if not isinstance(page, dict) or not isinstance(page.get("artifacts"), list):
            raise ValueError("artifact response is missing an artifacts list")

        for artifact in page["artifacts"]:
            if not isinstance(artifact, dict) or artifact.get("expired") is not False:
                continue

            name = artifact.get("name")
            if not isinstance(name, str):
                continue
            match = ARTIFACT_NAME.fullmatch(name)
            if match is None or match.group("run_id") != run_id:
                continue
            candidates.append((int(match.group("attempt")), name))

    if not candidates:
        raise ValueError(
            f"no unexpired MIPS smoke result artifact for workflow run {run_id}"
        )

    return max(candidates)[1]


def main() -> int:
    if len(sys.argv) != 2:
        print(f"usage: {sys.argv[0]} <workflow-run-id>", file=sys.stderr)
        return 2

    try:
        payload = json.load(sys.stdin)
        artifact_name = select_artifact_name(payload, sys.argv[1])
    except (json.JSONDecodeError, ValueError) as error:
        print(f"::error::{error}", file=sys.stderr)
        return 1

    print(artifact_name)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
