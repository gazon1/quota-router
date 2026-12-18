import { useQuery } from "@tanstack/react-query";
import { Alert, Badge, Card, Group, Table, Text } from "@mantine/core";
import { api } from "../api";

export default function Dashboard() {
  const config = useQuery({ queryKey: ["admin", "config"], queryFn: api.config });

  if (config.isError) {
    return (
      <Card>
        <Text c="red">Cannot read the effective configuration: {String(config.error)}</Text>
      </Card>
    );
  }
  if (!config.data) {
    return <Text>Loading effective configuration...</Text>;
  }

  const data = config.data;
  const aliasCount = Object.keys(data.config.catalogue.aliases).length;

  return (
    <Card>
      <Group justify="space-between" mb="md">
        <Text fw={700}>Effective configuration</Text>
        <Badge color={data.restart_required ? "orange" : "green"}>
          {data.restart_required ? "restart required" : "active"}
        </Badge>
      </Group>
      {!data.crash_durability_confirmed && (
        <Alert color="orange" mb="md">
          Revision {data.desired_revision} is published, but the directory fsync failed. It is
          visible to a restart but may not survive an abrupt crash; a later successful change
          re-runs the fsync.
        </Alert>
      )}
      <Table>
        <Table.Tbody>
          <Table.Tr>
            <Table.Td>Desired revision</Table.Td>
            <Table.Td>{data.desired_revision}</Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td>Active revision</Table.Td>
            <Table.Td>{data.active_revision}</Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td>Desired fingerprint</Table.Td>
            <Table.Td>{data.fingerprint}</Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td>Active fingerprint</Table.Td>
            <Table.Td>{data.active_fingerprint}</Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td>Routing mode</Table.Td>
            <Table.Td>{data.config.routing.mode}</Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td>Catalogue aliases</Table.Td>
            <Table.Td>{aliasCount}</Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td>Durable revisions</Table.Td>
            <Table.Td>{String(data.config.admin.durable_revisions)}</Table.Td>
          </Table.Tr>
          <Table.Tr>
            <Table.Td>Crash durability confirmed</Table.Td>
            <Table.Td>{String(data.crash_durability_confirmed)}</Table.Td>
          </Table.Tr>
        </Table.Tbody>
      </Table>
    </Card>
  );
}
