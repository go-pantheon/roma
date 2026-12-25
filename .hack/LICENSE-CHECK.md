# Dependency licenses

Use Go from `go.mod` and put `go-licenses` v2.0.1 on PATH. Prepare the module cache and local dependencies before running checks. See [development checks](../docs/conventions.md) for the hook prerequisites.

Run these commands from the repository root. Install the hooks once per checkout.

```sh
python3 -B tools/quality.py install
python3 -B tools/quality.py licenses
```

The check allows MIT, Apache-2.0, BSD-2-Clause, BSD-3-Clause, ISC and MPL-2.0. If it fails, inspect the reported dependency and its license before retrying. Use `make license-check` to enforce offline module resolution.

## Manual reports

Run `make license-report` separately. It writes `third-party-licenses.{linux,darwin,windows}.md`, `license-dependencies.csv` and the `licenses/` directory at the repository root. Move any existing `licenses/` directory first. The Markdown and CSV files are overwritten.
