# Spec Delta

## ADDED Requirements

### Requirement: All metric exporters share a single meter provider

The system SHALL install at most one global OpenTelemetry meter provider per process. That provider MUST carry a reader for every enabled metric exporter (OTLP/stdout when OTel is enabled, Prometheus when Prometheus is enabled). Every ncps instrument therefore reaches every enabled exporter, whether it was created at package init or after startup. When no metric exporter is enabled, the system MUST NOT build or install a meter provider.

#### Scenario: Init-time counters reach Prometheus with OTel also enabled

- **WHEN** ncps starts with both OTel and Prometheus enabled and `GET /metrics` is scraped with no traffic
- **THEN** the response includes `ncps_nar_served_total` and `ncps_narinfo_served_total` at value `0`

#### Scenario: Init-time counters reach Prometheus with OTel disabled

- **WHEN** ncps starts with Prometheus enabled and OTel disabled and `GET /metrics` is scraped with no traffic
- **THEN** the response includes `ncps_nar_served_total` and `ncps_narinfo_served_total` at value `0`

#### Scenario: Late-created instruments reach every enabled exporter

- **WHEN** both OTel and Prometheus are enabled and an instrument is created after metrics setup has completed
- **THEN** measurements recorded on it are collected by both the Prometheus reader and the OTel reader

#### Scenario: No meter provider when metrics are disabled

- **WHEN** ncps runs with both OTel and Prometheus disabled
- **THEN** the global meter provider remains the OpenTelemetry default (no-op delegate) and no periodic metric collection runs
