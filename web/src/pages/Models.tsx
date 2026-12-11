import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Alert, Button, Table, Text } from "@mantine/core";
import { api, ApiError, Model } from "../api";

export default function Models() {
  const config = useQuery({ queryKey: ["admin", "config"], queryFn: api.config });
  const models = useQuery({ queryKey: ["admin", "models"], queryFn: api.models });
  const queryClient = useQueryClient();
  const readOnly = config.data ? !config.data.config.admin.durable_revisions : true;
  const toggle = useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) =>
      api.setModel(id, enabled, config.data!.desired_revision),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["admin"] }),
  });

  if (config.isError || models.isError) {
    return <Alert color="red">Cannot read models: {String(config.error ?? models.error)}</Alert>;
  }
  if (!config.data || !models.data) {
    return <Text>Loading models...</Text>;
  }

  return (
    <>
      {readOnly && (
        <Alert color="orange" mb="md">
          Mutations are unavailable: admin.config_path is not configured, so revisions would not be
          durable. This UI is read-only until a durable operator config path is set.
        </Alert>
      )}
      {toggle.isError && (
        <Alert color="red" mb="md">
          {toggle.error instanceof ApiError && toggle.error.status === 409
            ? "Revision conflict: reload the page before changing the model again."
            : String(toggle.error)}
        </Alert>
      )}
      <Table>
        <Table.Thead>
          <Table.Tr>
            <Table.Th>Alias</Table.Th>
            <Table.Th>Model</Table.Th>
            <Table.Th>Provider</Table.Th>
            <Table.Th>Context</Table.Th>
            <Table.Th>Tasks</Table.Th>
            <Table.Th>Enabled</Table.Th>
            <Table.Th>Action</Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {Object.entries(models.data).map(([id, model]) => {
            const view = config.data!.config.litellm.model_aliases[id];
            return (
              <Table.Tr key={id}>
                <Table.Td>{id}</Table.Td>
                <Table.Td>{view?.model ?? "-"}</Table.Td>
                <Table.Td>{view?.provider ?? "-"}</Table.Td>
                <Table.Td>{view?.context_limit || "unverified"}</Table.Td>
                <Table.Td>{view?.tasks?.join(", ") || "-"}</Table.Td>
                <Table.Td>{String((model as Model).enabled)}</Table.Td>
                <Table.Td>
                  <Button
                    size="xs"
                    disabled={toggle.isPending || readOnly}
                    onClick={() => {
                      if (!window.confirm(`Change model ${id} to ${!model.enabled}? This is restart-required.`)) return;
                      toggle.mutate({ id, enabled: !model.enabled });
                    }}
                  >
                    {model.enabled ? "Disable" : "Enable"}
                  </Button>
                </Table.Td>
              </Table.Tr>
            );
          })}
        </Table.Tbody>
      </Table>
    </>
  );
}
