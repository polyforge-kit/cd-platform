# Electron fixture

This minimal Electron application verifies the `macos-electron` build target.
Its dependency versions are pinned in `package.json` and `package-lock.json`.
Tests copy it into a temporary Git repository; generated `node_modules`,
`dist`, and `.app` files are never committed.
