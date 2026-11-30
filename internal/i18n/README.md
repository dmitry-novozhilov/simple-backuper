# Message catalogs

The English text at the call site is also the fallback. For a new label or
prompt, call `i18n.T("English text")` and add one entry to the relevant
JSON catalog, with both a `ru` and an `es` value. The catalogs are embedded
at build time and shared by the CLI and GUI. No external files or network
requests are needed at runtime.

Translate the **format**, before formatting its arguments. Keep the format
verbs, meaningful whitespace and command-line examples intact. Never call
`T` on a filename, backup name, arbitrary command output or configuration
value, even if its text happens to match a label. Translate an internal
status or command identifier only at the point where it is displayed.

Run `go test ./internal/i18n` to check the catalogs. To preview the CLI
without changing your system locale, run `LC_ALL=es_ES.UTF-8 go run . help`.
