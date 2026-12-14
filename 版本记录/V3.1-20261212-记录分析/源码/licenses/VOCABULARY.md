# Local Vocabulary Statistics

The `1.2.1-local-vocabulary` build adds the vocabulary page while preserving
the previous database, search-index, and nested WeChat-directory fixes.
Chat records are read locally. No analysis service is called.

## Definitions

- Words: GSE accurate Chinese segmentation with its embedded simplified Chinese
  dictionary and HMM. Keep letter-containing tokens of at least two Unicode
  characters, filter the application's stop words, and normalize Latin case.
- Single-character replies: the cleaned complete message contains one Han
  character after removing surrounding whitespace, punctuation, and symbols.
- Repeated phrases: complete clauses separated by whitespace, punctuation, or
  symbols, 2 to 12 Unicode characters long, containing a letter, appearing
  at least twice in the selected person's messages or in the combined scope.
  No arbitrary substring extraction or linguistic claim of being a habit.
- Characters: every Han character in the cleaned text, including common
  function characters. This differs from standalone replies.
- All metrics exclude HTTP/HTTPS and www links, square-bracket emoji labels,
  and HTML-like tags. Other text surrounding these spans is retained.
- Count means occurrences; Messages means distinct messages containing the
  term. Combined totals merge both participants before selecting the top 40.
  Equal counts sort lexically for stable results.

## Scope And UI

The overview word charts show the top 15. The vocabulary page shows up to 40
entries with scrolling, separately for self, other/group members, and both.
Every imported text message in the selected conversation participates, without
the old 30,000-message cap or 80-character truncation.

Characters additionally support all imported conversations through
`GET /api/global_characters`. The coverage count is the number of imported
text messages examined, including messages that leave no eligible terms.
Import/sender classification is inherited from the stored records.

Segmentation and short-clause detection remain approximate, especially for
names, slang, and phrases embedded inside longer clauses.

## Verification

`go test -race -count=1 ./...` covers segmentation, noise boundaries, counts,
single replies versus characters, complete phrases, long-message tails,
messages beyond the former sample limit, global scope, merging, and existing
import/search regressions. Browser checks live under `work/browser-check` in
the parent workspace and use synthetic labels for screenshots.

The local installed executable and HTML were backed up before replacement.
No chat reimport, schema migration, or search reindex is required.
