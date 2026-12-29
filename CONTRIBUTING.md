# Contributing

Issues and pull requests are welcome.

```sh
go vet ./... && go test -race ./...
go build -trimpath -o bin/wa-secure .
```

Set `WA_DATA` to an empty folder while developing, so your real chats stay out of
it. Use made-up names and numbers (such as `12025550123`) in tests and issues.

Pull requests that add a network port, let the AI read files outside the outbox,
or add bulk messaging won't be merged.
