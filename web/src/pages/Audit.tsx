import { useQuery } from "@tanstack/react-query";
import { Text } from "@mantine/core";
import { api } from "../api";

export default function Audit() {
  const { data } = useQuery({ queryKey: ["admin", "audit"], queryFn: api.audit });
  return (
    <Text>
      Revisions: {data?.revisions?.join(", ") ?? "-"}
    </Text>
  );
}
