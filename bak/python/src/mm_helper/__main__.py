from __future__ import annotations

import argparse
import os

import uvicorn

from mm_helper.settings import load_env


def main(argv: list[str] | None = None) -> None:
    parser = argparse.ArgumentParser(prog="mm-helper")
    parser.add_argument("--demo", action="store_true", help="Run with local demo data (MM_DEMO=1)")
    args = parser.parse_args(argv)

    if args.demo:
        os.environ["MM_DEMO"] = "1"

    env = load_env()
    uvicorn.run(
        "mm_helper.web:create_app",
        factory=True,
        host=env.host,
        port=env.port,
    )


if __name__ == "__main__":
    main()
