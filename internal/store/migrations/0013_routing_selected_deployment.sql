-- The deployment identity chosen for a routing decision. It is captured at
-- decision time because the catalogue mapping may change later; the request-
-- scoped alias handoff must enforce what Go chose, not what a newer config says.

-- +goose Up
ALTER TABLE routing_decisions ADD COLUMN selected_deployment TEXT;

-- +goose Down
ALTER TABLE routing_decisions DROP COLUMN selected_deployment;
