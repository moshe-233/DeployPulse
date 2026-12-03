package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

// MetricsSnapshot holds durable state counters read from SQLite for Prometheus exposition.
type MetricsSnapshot struct {
	Services    []ServiceMetric
	Deployments []DeploymentMetric
	Rollbacks   []DeploymentMetric
	Incidents   []IncidentMetric
}

type ServiceMetric struct {
	Service             string
	CircuitOpen         bool
	ConsecutiveFailures int64
}

type DeploymentMetric struct {
	Service     string
	TriggerType string
	Result      string
	Count       int64
}

type IncidentMetric struct {
	Service       string
	TriggerSource string
	Count         int64
}

// MetricsSnapshot aggregates durable control-plane metrics from the four core tables.
func (db *DB) MetricsSnapshot(ctx context.Context) (MetricsSnapshot, error) {
	if db == nil || db.readDB == nil {
		return MetricsSnapshot{}, fmt.Errorf("%w: store is not initialized", domain.ErrInvalidInput)
	}
	var snapshot MetricsSnapshot

	serviceRows, err := db.readDB.QueryContext(ctx, `
		SELECT name, circuit_state, consecutive_failures
		FROM services
		ORDER BY name ASC`)
	if err != nil {
		return MetricsSnapshot{}, fmt.Errorf("query service metrics: %w", err)
	}
	defer serviceRows.Close()
	for serviceRows.Next() {
		var item ServiceMetric
		var state string
		if err := serviceRows.Scan(&item.Service, &state, &item.ConsecutiveFailures); err != nil {
			return MetricsSnapshot{}, fmt.Errorf("scan service metric: %w", err)
		}
		item.CircuitOpen = domain.Circuit(state) == domain.Open
		snapshot.Services = append(snapshot.Services, item)
	}
	if err := serviceRows.Err(); err != nil {
		return MetricsSnapshot{}, fmt.Errorf("iterate service metrics: %w", err)
	}

	deployRows, err := db.readDB.QueryContext(ctx, `
		SELECT service_name, trigger_type, status, COUNT(*)
		FROM deployments
		WHERE status IN ('SUCCEEDED', 'FAILED')
		GROUP BY service_name, trigger_type, status
		ORDER BY service_name ASC, trigger_type ASC, status ASC`)
	if err != nil {
		return MetricsSnapshot{}, fmt.Errorf("query deployment metrics: %w", err)
	}
	defer deployRows.Close()
	for deployRows.Next() {
		var item DeploymentMetric
		var status string
		if err := deployRows.Scan(&item.Service, &item.TriggerType, &status, &item.Count); err != nil {
			return MetricsSnapshot{}, fmt.Errorf("scan deployment metric: %w", err)
		}
		item.Result = strings.ToLower(status)
		snapshot.Deployments = append(snapshot.Deployments, item)
		if item.TriggerType == string(domain.AutoRollback) || item.TriggerType == string(domain.ManualRollback) {
			snapshot.Rollbacks = append(snapshot.Rollbacks, item)
		}
	}
	if err := deployRows.Err(); err != nil {
		return MetricsSnapshot{}, fmt.Errorf("iterate deployment metrics: %w", err)
	}

	incidentRows, err := db.readDB.QueryContext(ctx, `
		SELECT service_name, trigger_source, COUNT(*)
		FROM incident_reports
		GROUP BY service_name, trigger_source
		ORDER BY service_name ASC, trigger_source ASC`)
	if err != nil {
		return MetricsSnapshot{}, fmt.Errorf("query incident metrics: %w", err)
	}
	defer incidentRows.Close()
	for incidentRows.Next() {
		var item IncidentMetric
		if err := incidentRows.Scan(&item.Service, &item.TriggerSource, &item.Count); err != nil {
			return MetricsSnapshot{}, fmt.Errorf("scan incident metric: %w", err)
		}
		snapshot.Incidents = append(snapshot.Incidents, item)
	}
	if err := incidentRows.Err(); err != nil {
		return MetricsSnapshot{}, fmt.Errorf("iterate incident metrics: %w", err)
	}

	return snapshot, nil
}
