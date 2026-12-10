import { Routes, Route, Link, useLocation } from "react-router-dom";
import { Alert, AppShell, Badge, Button, Group, NavLink, Stack, Text, TextInput } from "@mantine/core";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import Dashboard from "./pages/Dashboard";
import Providers from "./pages/Providers";
import Models from "./pages/Models";
import Audit from "./pages/Audit";
import { api, clearOperatorToken, getOperatorToken, setOperatorToken } from "./api";

const nav = [
  { to: "/", label: "Dashboard" },
  { to: "/providers", label: "Providers" },
  { to: "/models", label: "Models" },
  { to: "/audit", label: "Audit" },
];

function TokenGate({ onSaved }: { onSaved: () => void }) {
  const [token, setToken] = useState(getOperatorToken());
  return (
    <Stack maw={520} mx="auto" mt="xl">
      <Text fw={700}>Operator authentication</Text>
      <Text size="sm">
        Enter the operator token configured as admin.token. It is kept only in this page's JavaScript
        memory; reloading or opening a new tab clears it and asks again. It is never written into the
        UI bundle or returned by the server.
      </Text>
      <TextInput
        label="Operator token"
        type="password"
        value={token}
        onChange={(event) => setToken(event.currentTarget.value)}
      />
      <Button
        onClick={() => {
          setOperatorToken(token);
          onSaved();
        }}
      >
        Use token
      </Button>
    </Stack>
  );
}

export default function App() {
  const location = useLocation();
  const pathname = location.pathname.replace(/^\/admin(?=\/|$)/, "") || "/";
  const queryClient = useQueryClient();
  const runtime = useQuery({ queryKey: ["admin", "runtime"], queryFn: api.runtimeConfig, retry: false });
  const needsToken = runtime.data?.token_required ?? false;
  const [hasToken, setHasToken] = useState(getOperatorToken() !== "");

  return (
    <AppShell header={{ height: 56 }} navbar={{ width: 200, breakpoint: "sm" }} padding="md">
      <AppShell.Header>
        <Group h="100%" px="md" justify="space-between">
          <Text fw={700}>quota-router operator</Text>
          <Group>
            {runtime.data ? (
              <Badge color={needsToken && !hasToken ? "red" : "green"}>
                {needsToken ? (hasToken ? "token set" : "token required") : "loopback tokenless"}
              </Badge>
            ) : (
              <Badge color="gray">runtime config unavailable</Badge>
            )}
            {hasToken && (
              <Button
                size="xs"
                variant="subtle"
                onClick={() => {
                  clearOperatorToken();
                  queryClient.clear();
                  setHasToken(false);
                }}
              >
                Clear token
              </Button>
            )}
          </Group>
        </Group>
      </AppShell.Header>
      <AppShell.Navbar p="sm">
        {nav.map((item) => (
          <NavLink
            key={item.to}
            component={Link}
            to={item.to}
            label={item.label}
            active={pathname === item.to}
          />
        ))}
      </AppShell.Navbar>
      <AppShell.Main>
        {runtime.isError && (
          <Alert color="red" mb="md">
            Cannot read the runtime configuration. Check that the UI is served from loopback.
          </Alert>
        )}
        {needsToken && !hasToken ? (
          <TokenGate
            onSaved={() => {
              setHasToken(getOperatorToken() !== "");
              queryClient.invalidateQueries();
            }}
          />
        ) : (
          <Routes>
            <Route path="/" element={<Dashboard />} />
            <Route path="/providers" element={<Providers />} />
            <Route path="/models" element={<Models />} />
            <Route path="/audit" element={<Audit />} />
          </Routes>
        )}
      </AppShell.Main>
    </AppShell>
  );
}
