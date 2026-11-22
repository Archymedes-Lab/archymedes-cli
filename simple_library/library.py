"""Core library logic."""

from __future__ import annotations

from typing import Any

from .storage import load_books, save_books


def add_book(title: str, author: str, path: str | None = None) -> dict[str, Any]:
    """Add a book to the library and return the new book record."""
    books = load_books(path or "library.json")
    book = {
        "id": len(books) + 1,
        "title": title.strip(),
        "author": author.strip(),
        "read": False,
    }
    books.append(book)
    save_books(books, path or "library.json")
    return book


def list_books(path: str | None = None) -> list[dict[str, Any]]:
    """Return all books in the library."""
    return load_books(path or "library.json")


def toggle_read(book_id: int, path: str | None = None) -> dict[str, Any] | None:
    """Flip the read status of a book by id. Returns the updated book or None."""
    books = load_books(path or "library.json")
    for book in books:
        if book.get("id") == book_id:
            book["read"] = not book.get("read", False)
            save_books(books, path or "library.json")
            return book
    return None


def delete_book(book_id: int, path: str | None = None) -> bool:
    """Remove a book by id. Returns True if deleted."""
    books = load_books(path or "library.json")
    for i, book in enumerate(books):
        if book.get("id") == book_id:
            books.pop(i)
            save_books(books, path or "library.json")
            return True
    return False
