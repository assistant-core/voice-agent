# Contributing

Thanks for helping. Issues and pull requests are welcome.

- **Bugs**: say what you did, what you expected and what happened. Logs help;
  remove keys and tokens first.
- **Changes**: open an issue first for anything large, such as a new provider or
  protocol feature, so that we can agree on the shape before you write it.

Before you send a pull request:

```bash
gofmt -l . && go vet ./... && go test -race ./...
```

- Keep one provider per step and no new dependencies without a good reason.
- Add a test for each behavior you change. The tests in `internal/api` run whole
  calls against fake providers.
- If a change can affect latency, run `go run ./cmd/probe -server …` before and
  after, and put both results in the pull request.
- Use [Conventional Commits](https://www.conventionalcommits.org) (`feat:`,
  `fix:`, `perf:`…).

By contributing you agree that your work is released under the [MIT License](LICENSE).
