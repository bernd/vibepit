# Context Map

## Contexts

- [netproxy](./netproxy/CONTEXT.md): the filtering egress proxy, a nested Go module that imports no vibepit packages. Its decisions are recorded in `netproxy/docs/adr/`.

Decisions that belong to vibepit as a whole are recorded in `docs/adr/`.

## Relationships

- **vibepit → netproxy**: vibepit embeds netproxy. It turns config files, sets, and presets into concrete rules, supplies the listener, resolver, and inspection CA, and stores whatever must outlive a proxy restart.
