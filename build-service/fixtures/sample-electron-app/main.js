const { app, BrowserWindow } = require("electron");

function createWindow() {
  const window = new BrowserWindow({
    width: 640,
    height: 420,
    title: "Polyforge Electron Sample",
    webPreferences: {
      contextIsolation: true,
      nodeIntegration: false
    }
  });

  window.loadURL(
    "data:text/html," +
      encodeURIComponent(
        "<!doctype html><html><head><title>Polyforge Electron Sample</title></head>" +
          "<body style=\"font-family: sans-serif; padding: 2rem\">" +
          "<h1>Polyforge build-service</h1><p>Minimal Electron fixture</p>" +
          "</body></html>"
      )
  );
}

app.whenReady().then(() => {
  createWindow();
  app.on("activate", () => {
    if (BrowserWindow.getAllWindows().length === 0) {
      createWindow();
    }
  });
});

app.on("window-all-closed", () => {
  if (process.platform !== "darwin") {
    app.quit();
  }
});
