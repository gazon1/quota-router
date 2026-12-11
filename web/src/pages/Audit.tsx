import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Alert, Button, Table, Text } from "@mantine/core";
import { api, ApiError } from "../api";

export default function Audit() {
  const config = useQuery({ queryKey: ["admin", "config"], queryFn: api.config });
  const audit = useQuery({ queryKey: ["admin", "audit"], queryFn: api.audit });
  const queryClient = useQueryClient();
  const readOnly = config.data ? !config.data.config.admin.durable_revisions : true;
  const rollback = useMutation({
    mutationFn: ({ revision }: { revision: number }) =>
      api.rollback(revision, config.data!.desired_revision),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["admin"] }),
  });

  if (audit.isError) {
    return <Alert color="red">Cannot read revision history: {String(audit.error)}</Alert>;
  }
  if (!audit.data) {
    return <Text>Loading revision history...</Text>;
  }

  return (
    <>
      {readOnly && (
        <Alert color="orange" mb="md">
          Rollback is unavailable: admin.config_path is not configured, so revisions are not durable.
        </Alert>
      )}
      {rollback.isError && (
        <Alert color="red" mb="md">
          {rollback.error instanceof ApiError && rollback.error.status === 409
            ? "Revision conflict: reload the page before rolling back."
            : String(rollback.error)}
        </Alert>
      )}
      <Table>
        <Table.Thead>
          <Table.Tr>
            <Table.Th>Revision</Table.Th>
            <Table.Th>Action</Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {audit.data.revisions.map((revision) => (
            <Table.Tr key={revision}>
              <Table.Td>{revision}</Table.Td>
              <Table.Td>
                <Button
                  size="xs"
                  variant="light"
                  disabled={!config.data || readOnly || revision === config.data.desired_revision || rollback.isPending}
                  onClick={() => {
                    if (!window.confirm(`Publish a new revision with the contents of revision ${revision}?`)) return;
                    rollback.mutate({ revision });
                  }}
                >
                  Roll back to this revision
                </Button>
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </>
  );
}
