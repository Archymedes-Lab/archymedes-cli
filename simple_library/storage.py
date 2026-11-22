"""JSON persistence for the book library."""

from __future__ import annotations

import json
import os
from typing import Any

DEFAULT_PATH = os.path.join(os.path.dirname(__file__), "library.json")


def load_books(path: str = DEFAULT_PATH) -> list[dict[str, Any]]:
    """Load books from the JSON file. Returns an empty list if missing/invalid."""
    if not os.path.exists(path):
        return []
    try:
        with open(path, "r", encoding="utf-8") as fh:
            data = json.load(fh)
        if isinstance(data, list):
            return data
    except (json.JSONDecodeError, OSError):
        pass
    return []


def save_books(books: list[dict[str, Any]], path: str = DEFAULT_PATH) -> None:
    """Write the book list to the JSON file."""
    with open(path, "w", encoding="utf-8") as fh:
        json.dump(books, fh, indent=2, ensure_ascii=False)
