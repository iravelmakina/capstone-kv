# Spec Delta

## MODIFIED Requirements

### Requirement: Table registration
The API SHALL register a table with a name, a partition key name and an optional sort key
name, for a caller whose API key has the `admin` scope (`api-keys`).

#### Scenario: New table
- **WHEN** a client with an `admin` key sends `POST /v1/tables` with a new name and a partition key
- **THEN** the response is 201 and the table can be used

#### Scenario: Duplicate table
- **WHEN** a client with an `admin` key registers a table whose name already exists
- **THEN** the response is 409 and the existing definition is unchanged

#### Scenario: Table without the admin scope
- **WHEN** a client whose key has no `admin` scope sends `POST /v1/tables`
- **THEN** the response is 403 and no table is created

### Requirement: Item operations
The API SHALL support CREATE (`PUT`), READ (`GET`), EXISTS (`HEAD`) and DELETE (`DELETE`)
on `/v1/tables/{table}/items/{pk}` and, for tables with a sort key, on
`/v1/tables/{table}/items/{pk}/{sk}`, for a caller whose API key has the operation's scope
(`api-keys`). Writes and reads carry the record's stamp (`record-versions`).

#### Scenario: Put then read
- **WHEN** a client with a `read` and `write` key puts a JSON object at a key and then reads that key
- **THEN** the read returns 200 and the same object

#### Scenario: Exists
- **WHEN** a client with a `read` key sends `HEAD` for a key that was put
- **THEN** the response is 200 with no body; for a key never put it is 404

#### Scenario: Delete
- **WHEN** a client with a `delete` and `read` key deletes a key that exists
- **THEN** the response is 204, and a following read returns 404

#### Scenario: Unknown table
- **WHEN** a client with a valid key uses a table that was never registered
- **THEN** the response is 404

#### Scenario: Wrong key shape
- **WHEN** a client with a valid key omits the sort key on a table that has one, or adds one to a table that doesn't
- **THEN** the response is 400

#### Scenario: No API key
- **WHEN** a client sends any item operation without an API key
- **THEN** the response is 401
