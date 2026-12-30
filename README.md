# arbordb

Set up and query [ArborDB](https://arbordb.io) from the command line.

```sh
arbordb login
arbordb init --namespace support --dims 1536
arbordb query 'search text "failed charge" limit 5'
```

`login` signs you in through your browser with your console account. `init` makes an API key for
one namespace of a non-production instance, saves it to `.env.local` with the instance's address,
and checks the connection. Your code then reads `ARBOR_ADDR`, `ARBOR_API_KEY` and `ARBOR_NAMESPACE`.

## Commands

| Command | What it does |
| --- | --- |
| `login`, `logout`, `whoami` | Sign in, sign out, show your teams |
| `init` | Connect the project in this folder, or check its connection |
| `instances list`, `instances create` | See instances; open the console's create page and wait |
| `namespaces list`, `namespaces create` | See and create namespaces |
| `keys list`, `keys create`, `keys revoke` | Manage API keys |
| `query` | Run a read-only ARQL query, or open a prompt |

## Your keys

- API keys are never printed, and can't be passed as an option.
- `init` refuses to write a key to a file git would track.
- Keys made here reach one namespace, expire in at most 90 days, and are never for production.
- Your sign-in is kept in the system keychain. `logout` removes it.
- Creating an instance costs money, so a person does it in the browser.

## Scripts and agents

Add `--json` for JSON output. The command then never asks a question: when it needs a choice, it
fails and says which option to pass. Errors are JSON on standard error, with a stable `code`.

| Exit code | Meaning |
| --- | --- |
| 0 | Done |
| 1 | Failed |
| 2 | Wrong use |
| 3 | A person needs to run `arbordb login` |
| 4 | Not allowed here; use the console |
| 5 | Pass an option to say which one |
| 6 | The database didn't answer |
