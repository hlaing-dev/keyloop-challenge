// Package testfixture holds the demo data IDs and Memory(), an in-memory
// store loaded with the Bristol rows of migrations/demo/seed.sql (the
// Manchester fleet rows there exist only for the make race demo), so unit tests
// and the real database share one fixture. Only test files import it.
package testfixture

import (
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
	"github.com/hlaing-dev/keyloop-challenge/internal/store/memory"
)

// Demo IDs (also used in README cURL examples).
var (
	Dealership = uuid.MustParse("d1000000-0000-0000-0000-000000000001")

	Bay1 = uuid.MustParse("b1000000-0000-0000-0000-000000000001")
	Bay2 = uuid.MustParse("b1000000-0000-0000-0000-000000000002")

	TechAlice = uuid.MustParse("e1000000-0000-0000-0000-000000000001") // general, tyres
	TechBen   = uuid.MustParse("e1000000-0000-0000-0000-000000000002") // general, ev
	TechChloe = uuid.MustParse("e1000000-0000-0000-0000-000000000003") // ev

	OilChange      = uuid.MustParse("a1000000-0000-0000-0000-000000000001") // 60m general
	AnnualService  = uuid.MustParse("a1000000-0000-0000-0000-000000000002") // 120m general
	EVBatteryCheck = uuid.MustParse("a1000000-0000-0000-0000-000000000003") // 90m ev
	TyreChange     = uuid.MustParse("a1000000-0000-0000-0000-000000000004") // 45m tyres

	CustomerJane = uuid.MustParse("c1000000-0000-0000-0000-000000000001")
	CustomerTom  = uuid.MustParse("c1000000-0000-0000-0000-000000000002")

	VehicleJane = uuid.MustParse("f1000000-0000-0000-0000-000000000001")
	VehicleTom  = uuid.MustParse("f1000000-0000-0000-0000-000000000002")
)

// Memory returns an in-memory store loaded with the demo data.
func Memory() *memory.Store {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		panic(err)
	}
	s := memory.New()
	s.AddDealership(domain.Dealership{
		ID: Dealership, Name: "Keyloop Motors Bristol", Location: loc,
		Opens: domain.NewClockTime(8, 0), Closes: domain.NewClockTime(18, 0),
	})
	s.AddBay(Dealership, domain.Resource{ID: Bay1, Name: "Bay 1"})
	s.AddBay(Dealership, domain.Resource{ID: Bay2, Name: "Bay 2"})
	s.AddTechnician(Dealership, domain.Technician{Resource: domain.Resource{ID: TechAlice, Name: "Alice"}, Skills: []string{"general", "tyres"}})
	s.AddTechnician(Dealership, domain.Technician{Resource: domain.Resource{ID: TechBen, Name: "Ben"}, Skills: []string{"general", "ev"}})
	s.AddTechnician(Dealership, domain.Technician{Resource: domain.Resource{ID: TechChloe, Name: "Chloe"}, Skills: []string{"ev"}})
	s.AddServiceType(domain.ServiceType{ID: OilChange, Name: "Oil change", Duration: 60 * time.Minute, RequiredSkill: "general"})
	s.AddServiceType(domain.ServiceType{ID: AnnualService, Name: "Annual service", Duration: 120 * time.Minute, RequiredSkill: "general"})
	s.AddServiceType(domain.ServiceType{ID: EVBatteryCheck, Name: "EV battery health check", Duration: 90 * time.Minute, RequiredSkill: "ev"})
	s.AddServiceType(domain.ServiceType{ID: TyreChange, Name: "Tyre replacement", Duration: 45 * time.Minute, RequiredSkill: "tyres"})
	s.AddCustomer(domain.Customer{ID: CustomerJane, Name: "Jane Doe"})
	s.AddCustomer(domain.Customer{ID: CustomerTom, Name: "Tom Lee"})
	s.AddVehicle(domain.Vehicle{ID: VehicleJane, CustomerID: CustomerJane, VIN: "WVWZZZ1JZXW000001", Make: "Volkswagen", Model: "Golf"})
	s.AddVehicle(domain.Vehicle{ID: VehicleTom, CustomerID: CustomerTom, VIN: "JTDBR32E720000002", Make: "Toyota", Model: "Corolla"})
	return s
}
