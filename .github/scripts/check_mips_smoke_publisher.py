import json
import sys
from typing import Any


PUBLISHER_JOB_NAME = "ops: publish-mips-smoke-results"


def has_publisher_job(payload: Any) -> bool:
    if isinstance(payload, list):
        pages = payload
    elif isinstance(payload, dict):
        pages = [payload]
    else:
        raise ValueError(
            "workflow jobs response must be an object or paginated object list"
        )

    for page in pages:
        if not isinstance(page, dict) or not isinstance(page.get("jobs"), list):
            raise ValueError("workflow jobs response is missing a jobs list")

        for job in page["jobs"]:
            if not isinstance(job, dict) or not isinstance(job.get("name"), str):
                raise ValueError("workflow jobs response contains an invalid job")
            if job["name"] == PUBLISHER_JOB_NAME:
                return True

    return False


def main() -> int:
    try:
        payload = json.load(sys.stdin)
        publisher_present = has_publisher_job(payload)
    except (json.JSONDecodeError, ValueError) as error:
        print(f"::error::{error}", file=sys.stderr)
        return 1

    print(str(publisher_present).lower())
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
