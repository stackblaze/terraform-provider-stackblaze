# Changelog

## Unreleased

### Fixed

- A command with a password typed into it (`PGPASSWORD=... psql`) no longer
  shows as a change on every plan. The API returns only the password as
  `********`; the rest of the command is still compared.

## 1.0.1 (unreleased)

### Fixed

- Removing the `email {}` block from a `stackblaze_app` now unlinks Email:
  the app loses its `SMTP_*` variables. Before, apply and plan were clean but
  the app stayed linked whenever no other add-on entry was sent, for example
  an app whose only add-on was email. An app with typed add-on blocks, now or
  in its previous state, always sends its full `addons` list (`[]` when
  empty), because the API reads a missing `addons` as "keep what the app has".
  Apps without typed blocks still leave `addons` to `spec_json`.
- The email warnings now depend on what the server did. Adding `email {}` to an
  existing app warns only if the app ends up without `SMTP_*`, which happens on
  servers that don't link Email on update or on plans without Email. Removing it
  warns only if the server left the app linked.

## 1.0.0

First release.
