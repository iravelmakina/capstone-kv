# Spec Delta

## ADDED Requirements

### Requirement: Listing tool
The MCP server SHALL expose `list_items(table, partitionKey?, after?, limit?)` with the
read-only hint, calling the store's item listing with its key and returning each item's key
attributes, version and value as stored data (as `read_item` does), plus the next-page
cursor. (ADR-0042)

#### Scenario: List a partition through MCP
- **WHEN** an MCP client calls `list_items` for table `orders` and partition `c-02`
- **THEN** it gets the partition's items, each with its version and its value marked as stored data

### Requirement: Read-only mode
Started with `--read-only` (or `KV_MCP_READ_ONLY=1`), the MCP server SHALL register only
`list_tables`, `read_item`, `item_exists` and `list_items`. Without it the server SHALL
offer the M4 tools plus `list_items`. (ADR-0042)

#### Scenario: Write tools absent
- **WHEN** an MCP client lists the tools of a server started with `--read-only`
- **THEN** the list holds exactly `list_tables`, `read_item`, `item_exists` and `list_items`

### Requirement: Request IDs returned
The MCP server SHALL send an `X-Request-ID` it generates with every store call and SHALL
return the IDs of a tool call's store requests in its result, so a result can be matched to
the coordinator's log lines. (ADR-0043)

#### Scenario: Trace a read
- **WHEN** an MCP client calls `read_item`
- **THEN** the result holds a request ID, and the coordinator's log line for that request carries the same ID and the key's name as principal
