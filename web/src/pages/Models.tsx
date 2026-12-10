import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Button, Table } from "@mantine/core";
import { api, ConfigResponse, Model } from "../api";

export default function Models() {
  const { data: config } = useQuery({ queryKey: ["admin", "config"], queryFn: api.config });
  const { data: models } = useQuery({ queryKey: ["admin", "models"], queryFn: api.models });
  const queryClient = useQueryClient();
  const toggle = useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) =>
      api.setModel(id, enabled, (config as ConfigResponse)?.desired_revision ?? 0),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["admin"] }),
  });

  return (
    <Table>
      <thead>
        <tr><th>ID</th><th>Enabled</th><th>Action</th></tr>
      </thead>
      <tbody>
        {Object.entries(models ?? {}).map(([id, model]: [string, Model]) => (
          <tr key={id}>
            <td>{id}</td>
            <td>{String(model.enabled)}</td>
            <td>
              <Button size="xs" onClick={() => {
                if (!window.confirm(`Change model ${id} to ${!model.enabled}?`)) return;
                toggle.mutate({ id, enabled: !model.enabled });
              }}>
                {model.enabled ? "Disable" : "Enable"}
              </Button>
            </td>
          </tr>
        ))}
      </tbody>
    </Table>
  );
}
