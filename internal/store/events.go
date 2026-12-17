package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-erp/backend/internal/events"
)

type EventPublisher interface {
	Publish(ctx context.Context, eventType string, data map[string]any, key string)
}

// TxEventPublisher enqueues an event inside the caller's transaction and
// reports whether it landed. Implemented by events.Bus; asserted for rather
// than required, so a test double supplying only Publish still works.
//
// It matters for events a ledger depends on: publishing after the commit leaves
// a window where the change is durable and the event is not.
type TxEventPublisher interface {
	PublishTx(ctx context.Context, tx pgx.Tx, eventType string, data map[string]any, key string) error
}

func (s *Store) SetEventBus(bus EventPublisher) {
	s.events = bus
}

func (s *Store) emit(ctx context.Context, eventType string, data map[string]any, key string) {
	if s == nil || s.events == nil {
		return
	}
	s.events.Publish(ctx, eventType, data, key)
}

func employeeEventData(e *Employee) map[string]any {
	if e == nil {
		return map[string]any{}
	}
	data := map[string]any{
		"employee_no":     e.EmployeeNo,
		"first_name":      e.FirstName,
		"last_name":       e.LastName,
		"status":          e.Status,
		"employment_type": e.EmploymentType,
		"job_title":       e.JobTitle,
	}
	if e.DepartmentCode != nil {
		data["department_code"] = *e.DepartmentCode
	}
	if e.PlantCode != nil {
		data["plant_code"] = *e.PlantCode
	}
	if e.OperatorRef != nil {
		data["operator_ref"] = *e.OperatorRef
	}
	if e.UserID != nil {
		data["user_id"] = e.UserID.String()
	}
	if e.ManagerEmployeeNo != nil {
		data["manager_employee_no"] = *e.ManagerEmployeeNo
	}
	return data
}

func (s *Store) emitEmployeeCreated(ctx context.Context, e *Employee) {
	s.emit(ctx, events.TypeEmployeeCreated, employeeEventData(e), e.EmployeeNo)
	s.notifyRosterChanged()
}

func (s *Store) emitEmployeeUpdated(ctx context.Context, e *Employee) {
	eventType := events.TypeEmployeeUpdated
	if e.Status == "terminated" {
		eventType = events.TypeEmployeeTerminated
	}
	s.emit(ctx, eventType, employeeEventData(e), e.EmployeeNo)
	s.notifyRosterChanged()
}

// departmentEventData is the payload of every erp.department.* event: enough
// for a consumer to keep a full copy of the department list. Departments have
// no parent in this model, so there is no parent_code. erp_departments has no
// updated_at column, so updated_at is the moment of the change being announced
// — it is stamped here, right after the write, and only ever moves forward.
func departmentEventData(d *Department, at time.Time) map[string]any {
	if d == nil {
		return map[string]any{}
	}
	data := map[string]any{
		"code":       d.Code,
		"name":       d.Name,
		"active":     d.Active,
		"updated_at": at.UTC().Format(time.RFC3339Nano),
	}
	if d.PlantCode != nil && *d.PlantCode != "" {
		data["plant_code"] = *d.PlantCode
	}
	return data
}

// departmentUpdateEventType names an update by what it did to the active flag:
// switching it off is a deactivation, switching it back on a reactivation, and
// anything else (a rename, a plant move, HR's own attrs) a plain update.
func departmentUpdateEventType(wasActive, isActive bool) string {
	switch {
	case wasActive && !isActive:
		return events.TypeDepartmentDeactivated
	case !wasActive && isActive:
		return events.TypeDepartmentReactivated
	default:
		return events.TypeDepartmentUpdated
	}
}

func (s *Store) emitDepartment(ctx context.Context, eventType string, d *Department) {
	if d == nil {
		return
	}
	s.emit(ctx, eventType, departmentEventData(d, time.Now()), d.Code)
}

func (s *Store) emitLeaveEvent(ctx context.Context, eventType string, lr *LeaveRequest) {
	if lr == nil {
		return
	}
	s.emit(ctx, eventType, map[string]any{
		"leave_request_id": lr.ID.String(),
		"employee_no":      lr.EmployeeNo,
		"leave_type_code":  lr.LeaveTypeCode,
		"starts_on":        lr.StartsOn.Format("2006-01-02"),
		"ends_on":          lr.EndsOn.Format("2006-01-02"),
		"days":             lr.Days,
		"status":           lr.Status,
	}, lr.EmployeeNo)
}

func productionOrderEventData(po *ProductionOrder) map[string]any {
	if po == nil {
		return map[string]any{}
	}
	data := map[string]any{
		"po_num":   po.PONum,
		"customer": po.Customer,
		"product":  po.Product,
		"qty_kg":   po.QtyKg,
		"status":   po.Status,
	}
	if po.OriginLot != nil {
		data["origin_lot"] = *po.OriginLot
	}
	if po.AssetTag != nil {
		data["asset_tag"] = *po.AssetTag
	}
	if po.DueAt != nil {
		data["due_at"] = po.DueAt.Format("2006-01-02T15:04:05Z07:00")
	}
	if po.ERPRef != nil {
		data["erp_ref"] = *po.ERPRef
	}
	return data
}

func (s *Store) emitProductionOrder(ctx context.Context, eventType string, po *ProductionOrder) {
	s.emit(ctx, eventType, productionOrderEventData(po), po.PONum)
}
