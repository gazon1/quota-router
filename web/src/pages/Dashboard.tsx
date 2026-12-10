import { useQuery } from "@tanstack/react-query";
import { Card, Text } from "@mantine/core";
import { api } from "../api";

export default function Dashboard() {
  const { data } = useQuery({ queryKey: ["admin", "config"], queryFn: api.config });
  return (
    <Card>
      <Text fw={700}>Effective config</Text>
      <Text>Desired revision: {data?.desired_revision ?? "-"}</Text>
      <Text>Restart required: {String(data?.restart_required ?? false)}</Text>
      <Text>Routing mode: {data?.config?.routing?.mode ?? "-"}</Text>
    </Card>
  );
}
