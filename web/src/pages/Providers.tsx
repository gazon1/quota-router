import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Button, Table } from "@mantine/core";
import { api, ConfigResponse, Provider } from "../api";

export default function Providers() {
  const { data: config } = useQuery({ queryKey: ["admin", "config"], queryFn: api.config });
  const { data: providers } = useQuery({ queryKey: ["admin", "providers"], queryFn: api.providers });
  const queryClient = useQueryClient();
  const toggle = useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) =>
      api.setProvider(id, enabled, (config as ConfigResponse)?.desired_revision ?? 0),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["admin"] }),
  });

  return (
    <Table>
      <thead>
        <tr><th>ID</th><th>Enabled</th><th>Action</th></tr>
      </thead>
      <tbody>
        {Object.entries(providers ?? {}).map(([id, provider]: [string, Provider]) => (
          <tr key={id}>
            <td>{id}</td>
            <td>{String(provider.enabled)}</td>
            <td>
              <Button size="xs" onClick={() => {
                if (!window.confirm(`Change provider ${id} to ${!provider.enabled}?`)) return;
                toggle.mutate({ id, enabled: !provider.enabled });
              }}>
                {provider.enabled ? "Disable" : "Enable"}
              </Button>
            </td>
          </tr>
        ))}
      </tbody>
    </Table>
  );
}
