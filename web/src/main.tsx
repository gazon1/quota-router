import React from "react";
import ReactDOM from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { HashRouter } from "react-router-dom";
import { MantineProvider } from "@mantine/core";
import App from "./App";

async function bootstrapAdminToken() {
  try {
    const response = await fetch("/admin/runtime-config");
    if (!response.ok) return;
    const data = await response.json();
    if (data && typeof data.token === "string") {
      window.__ADMIN_TOKEN__ = data.token;
    }
  } catch {
    // The UI can still render read-only; API calls will surface the 403.
  }
}

async function main() {
  await bootstrapAdminToken();
  const queryClient = new QueryClient();

  ReactDOM.createRoot(document.getElementById("root")!).render(
    <React.StrictMode>
      <MantineProvider>
        <QueryClientProvider client={queryClient}>
          <HashRouter>
            <App />
          </HashRouter>
        </QueryClientProvider>
      </MantineProvider>
    </React.StrictMode>
  );
}

void main();
