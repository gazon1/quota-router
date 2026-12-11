import React from "react";
import ReactDOM from "react-dom/client";
import { createBrowserRouter, RouterProvider } from "react-router-dom";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MantineProvider } from "@mantine/core";
import App from "./App";

async function bootstrap() {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: {
        retry: false,
        // The operator UI polls the management API; it never treats a cached
        // desired revision as the current one.
        refetchOnWindowFocus: true,
      },
    },
  });

  // The Go server serves the UI under /admin. The router basename keeps the
  // app's own paths absolute from the root ("/", "/providers", ...) while
  // the browser address stays under /admin.
  // App owns the nested operator routes. The outside route must match every
  // path under the /admin basename, otherwise a nav click replaces the page
  // with an empty router match.
  const router = createBrowserRouter([{ path: "*", element: <App /> }], { basename: "/admin" });

  ReactDOM.createRoot(document.getElementById("root")!).render(
    <React.StrictMode>
      <MantineProvider>
        <QueryClientProvider client={queryClient}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      </MantineProvider>
    </React.StrictMode>
  );
}

void bootstrap();
