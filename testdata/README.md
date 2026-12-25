# Golden output

`golden/` holds the page and SVG the dashboard renders for each scenario in
`golden_test.go`. `golden-no-tzdata/` holds the same output from a system
without a time zone database, which is how the released container image runs.

Check both after a change:

```bash
go test -run TestRenderedDashboardMatchesGolden .
CGO_ENABLED=0 GOOS=linux go test -c -o /tmp/kindle.test .
docker run --rm -v "$PWD:/src" -w /src --entrypoint /src/kindle.test \
  cgr.dev/chainguard/static:latest -test.run TestRenderedDashboardMatchesGolden
```

Add `-update` to rewrite a set after an
intended change, then review the diff.
