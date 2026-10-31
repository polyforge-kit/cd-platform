# Target examples

`ios`, `android`, and `web` are documented extension points, not active build
targets. The loader reads only top-level `.json` files, so `.json.example`
files are never loaded. Their settings schemas will be defined when each
target gets a real plugin and a real build object.
