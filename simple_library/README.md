# Simple Library

A tiny command-line book library tracker written in Python. Books are stored in a local JSON file (`library.json`).

## Features

- Add a book (title, author, read status)
- List all books
- Mark a book as read / unread
- Delete a book
- Persist data to JSON

## Run

```bash
python3 -m simple_library.cli
```

## Example session

```
$ python3 -m simple_library.cli
1) List books
2) Add book
3) Mark as read/unread
4) Delete book
5) Exit
Choose an option: 2
Title: The Pragmatic Programmer
Author: Andy Hunt, David Thomas
Added.
...
```
