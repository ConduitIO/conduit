# Kafka Connect migration report

1 connectors, 5 keys: 0 translated, 0 approximated, 5 unsupported, 5 blocking.

## os-orders

- Class: `io.aiven.kafka.connect.opensearch.OpenSearchSinkConnector`
- Role: unknown
- Pipeline: none written

0 of 5 keys translated with no remark.

| | Key | Location | Code | Reason | Fix |
| --- | --- | --- | --- | --- | --- |
| blocking | `connector.class` | connector.json#/config/connector.class | `kc.connector_class_unsupported` | The connector class io.aiven.kafka.connect.opensearch.OpenSearchSinkConnector has no Conduit mapping in this version. | Keep this connector on Kafka Connect. `conduit migrate kafka-connect --help` lists the classes this version migrates. |
| blocking | `tasks.max` | connector.json#/config/tasks.max | `kc.connector_class_unsupported` | The connector class io.aiven.kafka.connect.opensearch.OpenSearchSinkConnector has no Conduit mapping in this version. | Keep this connector on Kafka Connect. `conduit migrate kafka-connect --help` lists the classes this version migrates. |
| blocking | `topics` | connector.json#/config/topics | `kc.connector_class_unsupported` | The connector class io.aiven.kafka.connect.opensearch.OpenSearchSinkConnector has no Conduit mapping in this version. | Keep this connector on Kafka Connect. `conduit migrate kafka-connect --help` lists the classes this version migrates. |
| blocking | `connection.url` | connector.json#/config/connection.url | `kc.connector_class_unsupported` | The connector class io.aiven.kafka.connect.opensearch.OpenSearchSinkConnector has no Conduit mapping in this version. | Keep this connector on Kafka Connect. `conduit migrate kafka-connect --help` lists the classes this version migrates. |
| blocking | `key.ignore` | connector.json#/config/key.ignore | `kc.connector_class_unsupported` | The connector class io.aiven.kafka.connect.opensearch.OpenSearchSinkConnector has no Conduit mapping in this version. | Keep this connector on Kafka Connect. `conduit migrate kafka-connect --help` lists the classes this version migrates. |

## Before you deploy

Nothing beyond the entries above.
