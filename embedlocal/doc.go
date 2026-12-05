// Package embedlocal finds or starts a local embeddings server.
// Call Endpoint when the app has no configured endpoint or the user chooses
// kennembed. By default, it prefers Ollama on its usual loopback port when
// nomic-embed-text:latest is installed.
// Set Options.SkipOllama to skip Ollama and select kennembed.
// Endpoint and Inspect probe Ollama for at most 500 milliseconds and refuse redirects.
// The returned /v1 base URL leaves model names and input recipes to the caller.
// Select FaceModel to discover kennembed directly. A missing requested model
// returns ErrNotFound so the caller can install it with app-owned consent.
// Without a caller deadline, startup waits at most two minutes. A detached
// startup continues loading after cancellation, and later callers can join it.
// Startup diagnostics live in kennembed.log in the shared data directory.
// For a built-in server endpoint, use BatchItems and RequestTimeout when the
// user has not set their own values, and send one request at a time.
//
// Call Inspect to check the shared installation and Ollama before presenting
// download choices. Its approximate DownloadBytes uses file types and sizes,
// without hashing model contents, and includes a pinned bundle upgrade even when
// an older bundle can still run. Install verifies cached model contents.
// Installing means approved work holds the install lock and a staging directory.
// The advisory snapshot leaves settings, endpoints, and indexing progress to apps.
//
// Call RecordChoice only after a successful explicit turn-on with the built-in server.
// At startup, call ChoiceRecorded to read the shared choice. Only the exact bytes
// `yes\n` under `~/.kenn/embeddings` count, regardless of `Options.DataDir`.
// On a read error, leave the shared choice off. Apps retain their own provider
// and enabled settings.
// RecordServer stores a separate server choice only after explicit consent for
// the named apps to send text there. App identifiers are exact and
// case-sensitive. ServerFor returns the server only for a named app. An
// unlisted app gets ok false and just the current Revision, so it can submit a
// complete Server after the user confirms. RecordServer checks the Revision
// under a cross-process lock, so an update based on an older read fails with
// ErrServerChanged instead of overwriting.
// Plaintext HTTP is accepted only for loopback; other servers need HTTPS.
// An app uses its own provider first, then its named server, then the built-in
// choice. On a server choice read error, leave that server off.
package embedlocal
