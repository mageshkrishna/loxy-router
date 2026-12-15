# Contributing

Bug reports, questions and pull requests are welcome. For anything larger than a small fix, open an issue first so that we can agree on the idea.

## Set up

You need Go 1.26.

```bash
git clone https://github.com/mageshkrishna/loxy-router && cd loxy-router
go build -o loxy-router .
./loxy-router -config config.yaml
```

Where things are: [Architecture, "Inside the code"](docs/architecture.md#inside-the-code).

## Before a pull request

```bash
gofmt -l .                      # must print nothing
go vet ./...
go test -race -count=1 ./...
helm lint charts/loxy-router    # if you changed the chart
```

CI runs the same checks on every pull request.

## Tests

| What | Needs | Run |
|---|---|---|
| Unit tests, with fake servers | Go | `go test -race ./...` |
| Features against a simulated vLLM | [llm-d-inference-sim](https://github.com/llm-d/llm-d-inference-sim) | `SIM=/path/to/sim test/local/features.sh` |
| Hash against exact routing | the same | `SIM=/path/to/sim test/local/run.sh` |
| Kubernetes | docker, kind, helm | [`test/e2e/run.sh`](test/e2e/README.md) |
| Real GPUs | a [Modal](https://modal.com) account, costs money | [Benchmarks](docs/benchmarks.md) |

`run.sh` uses a small cache on purpose, so some simulator versions answer 500 when it is full.

**A test for a fix must fail without the fix.** Undo your change once and check that the test goes red. This sounds
obvious, but some of our own tests passed without testing anything.

## Style

- [Google Go style](https://google.github.io/styleguide/go/guide), one topic per file, standard library first. Ask before adding a dependency.
- Comments say **why**, not what.
- A missing signal must never cause an error. Fall back to the simpler rule.
- Never hold a lock during a network call.
- Anything keyed by client input needs a size limit.

## Documentation

A change that users can notice also changes the docs:

| You changed | Update |
|---|---|
| A setting | `docs/configuration.md`, and `values.yaml` if the chart has it |
| A fixed number or a limit | `docs/limits.md` |
| A metric or log message | `docs/monitoring.md` |
| A status code or header | `docs/api.md` |
| Anything users notice | `CHANGELOG.md`, under *Unreleased* |

Write in plain words. Say what works, and state limits that users need to know neutrally. Benchmark numbers need the hardware, the model and the number of runs.

## Releasing (maintainer)

1. In `CHANGELOG.md`, rename *Unreleased* to the new version with its date.
2. Update the version in `Chart.yaml`, `deploy/kubernetes/loxy-epp.yaml` and the install commands (`git grep` the old version).
3. Push a tag such as `v0.3.0`. GitHub Actions builds the binaries, the Docker image and the Helm chart.
