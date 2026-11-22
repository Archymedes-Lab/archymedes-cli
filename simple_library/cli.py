"""Command-line interface for the book library."""

from __future__ import annotations

import sys

from .library import add_book, delete_book, list_books, toggle_read


MENU = (
    "\n1) List books\n"
    "2) Add book\n"
    "3) Mark as read/unread\n"
    "4) Delete book\n"
    "5) Exit\n"
    "Choose an option: "
)


def print_books(books: list[dict]) -> None:
    if not books:
        print("No books in the library yet.")
        return
    for b in books:
        status = "read" if b.get("read") else "unread"
        print(f"[{b.get('id')}] {b.get('title')} by {b.get('author')} ({status})")


def main() -> None:
    while True:
        try:
            choice = input(MENU).strip()
        except (EOFError, KeyboardInterrupt):
            print("\nGoodbye!")
            break

        if choice == "1":
            print_books(list_books())
        elif choice == "2":
            title = input("Title: ").strip()
            author = input("Author: ").strip()
            if not title or not author:
                print("Title and author are required.")
                continue
            book = add_book(title, author)
            print(f'Added: "{book["title"]}" by {book["author"]}')
        elif choice == "3":
            books = list_books()
            print_books(books)
            try:
                book_id = int(input("Book id to toggle: ").strip())
            except ValueError:
                print("Invalid id.")
                continue
            updated = toggle_read(book_id)
            if updated:
                status = "read" if updated["read"] else "unread"
                print(f'Marked "{updated["title"]}" as {status}.')
            else:
                print("Book not found.")
        elif choice == "4":
            books = list_books()
            print_books(books)
            try:
                book_id = int(input("Book id to delete: ").strip())
            except ValueError:
                print("Invalid id.")
                continue
            if delete_book(book_id):
                print("Deleted.")
            else:
                print("Book not found.")
        elif choice == "5":
            print("Goodbye!")
            break
        else:
            print("Invalid option, try again.")


if __name__ == "__main__":
    main()
