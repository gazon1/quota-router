import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Alert, Button, Table, Text } from "@mantine/core";
import { api, ApiError, ProviderView } from "../api";

export default function Providers() {
  const config = useQuery({ queryKey: ["admin", "config"], queryFn: api.config });
  const providers = useQuery({ queryKey: ["admin", "providers"], queryFn: api.providers });
  const queryClient = useQueryClient();
  const readOnly = config.data ? !config.data.config.admin.durable_revisions : true;
  const toggle = useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) =>
      api.setProvider(id, enabled, config.data!.desired_revision),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["admin"] }),
  });

  if (config.isError || providers.isError) {
    return <Alert color="red">Cannot read providers: {String(config.error ?? providers.error)}</Alert>;
  }
  if (!config.data || !providers.data) {
    return <Text>Loading providers...</Text>;
  }

  const typed = config.data.config.providers;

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
            ? "Revision conflict: reload the page before changing the provider again."
            : String(toggle.error)}
        </Alert>
      )}
      <Table>
        <Table.Thead>
          <Table.Tr>
            <Table.Th>ID</Table.Th>
            <Table.Th>Enabled (API)</Table.Th>
            <Table.Th>Enabled (effective)</Table.Th>
            <Table.Th>Credential</Table.Th>
            <Table.Th>Models</Table.Th>
            <Table.Th>Action</Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {Object.entries(providers.data).map(([id, provider]) => {
            const effective = typed[id] as ProviderView | undefined;
            const models = Object.entries(config.data!.config.litellm.model_aliases)
              .filter(([, model]) => model.provider === id)
              .map(([alias]) => alias);
            return (
              <Table.Tr key={id}>
                <Table.Td>{id}</Table.Td>
                <Table.Td>{String(provider.enabled)}</Table.Td>
                <Table.Td>{String(effective?.enabled ?? provider.enabled)}</Table.Td>
                <Table.Td>{effective?.api_key_configured ? "configured" : "not configured"}</Table.Td>
                <Table.Td>{models.join(", ") || "-"}</Table.Td>
                <Table.Td>
                  <Button
                    size="xs"
                    disabled={toggle.isPending || readOnly}
                    onClick={() => {
                      if (!window.confirm(`Change provider ${id} to ${!provider.enabled}? This is restart-required.`)) return;
                      toggle.mutate({ id, enabled: !provider.enabled });
                    }}
                  >
                    {provider.enabled ? "Disable" : "Enable"}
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
