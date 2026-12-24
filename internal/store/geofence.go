package store

/*
Where a punch was made, checked here rather than in the browser.

The IAG HR app checked a clock-in against the sites, blocks and route
corridors HR set up, and refused one from outside them. The clock routes here
took any punch, so the check held only for people who used the app's button:
anything that called the route directly skipped it. Ordinary staff could not
even read the fences, so for them the browser refused every punch.

This is the same rule the app uses (src/lib/geofence.ts), so a punch gets the
same answer on both sides:

  - a person assigned to a route corridor passes inside that corridor's width;
  - otherwise the punch must fall inside the radius of a site or block — the
    person's own site when one is set on their record, any active one when not;
  - up to 50 m of the device's stated GPS accuracy is allowed in their favour;
  - within one and a half times the radius is "Flagged", further is "Outside".
*/

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

const earthRadiusM = 6_371_000.0

// GeoPoint is a latitude and longitude in degrees.
type GeoPoint struct {
	Lat float64
	Lng float64
}

// GeofenceZone is one site or block: a centre and a radius.
type GeofenceZone struct {
	Name    string
	Kind    string // site | block
	Site    string // the site a block belongs to; a site's own name
	ID      string
	Centre  GeoPoint
	RadiusM float64
	Active  bool
}

// RouteCorridor is a path field staff work along, with a width either side.
type RouteCorridor struct {
	Name      string
	ID        string
	WidthM    float64
	Waypoints []GeoPoint
	Active    bool
}

// GeofenceCheck is the verdict on one punch's location.
type GeofenceCheck struct {
	Status    string // Verified | Flagged | Outside | Unchecked
	Zone      string
	ZoneKind  string // site | block | route
	DistanceM *int
	Note      string
}

// Allowed reports whether the punch is inside a fence.
func (g GeofenceCheck) Allowed() bool { return g.Status == "Verified" }

func haversineM(a, b GeoPoint) float64 {
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat := rad(b.Lat - a.Lat)
	dLng := rad(b.Lng - a.Lng)
	h := math.Pow(math.Sin(dLat/2), 2) + math.Cos(rad(a.Lat))*math.Cos(rad(b.Lat))*math.Pow(math.Sin(dLng/2), 2)
	return 2 * earthRadiusM * math.Asin(math.Min(1, math.Sqrt(h)))
}

// distanceToSegmentM is the distance from p to segment ab, on a local flat
// projection: the corridors are a few kilometres long, not continents.
func distanceToSegmentM(p, a, b GeoPoint) float64 {
	lat0 := ((a.Lat + b.Lat) / 2) * math.Pi / 180
	xy := func(q GeoPoint) (float64, float64) {
		return (q.Lng - a.Lng) * math.Pi / 180 * math.Cos(lat0) * earthRadiusM,
			(q.Lat - a.Lat) * math.Pi / 180 * earthRadiusM
	}
	px, py := xy(p)
	bx, by := xy(b)
	len2 := bx*bx + by*by
	if len2 < 1 {
		return haversineM(p, a)
	}
	t := math.Max(0, math.Min(1, (px*bx+py*by)/len2))
	return math.Hypot(px-t*bx, py-t*by)
}

func distanceToPolylineM(p GeoPoint, pts []GeoPoint) float64 {
	switch len(pts) {
	case 0:
		return math.Inf(1)
	case 1:
		return haversineM(p, pts[0])
	}
	best := math.Inf(1)
	for i := 1; i < len(pts); i++ {
		best = math.Min(best, distanceToSegmentM(p, pts[i-1], pts[i]))
	}
	return best
}

var inactiveStatus = regexp.MustCompile(`(?i)^(inactive|disabled|archived|closed)$`)

func fieldString(data map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := data[k]; ok && v != nil {
			if s := strings.TrimSpace(fmt.Sprint(v)); s != "" {
				return s
			}
		}
	}
	return ""
}

func fieldFloat(data map[string]any, keys ...string) (float64, bool) {
	s := fieldString(data, keys...)
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// ZoneFromData reads a site or block row of the HR module store.
func ZoneFromData(id string, data map[string]any, kind string) (GeofenceZone, bool) {
	lat, okLat := fieldFloat(data, "latitude")
	lng, okLng := fieldFloat(data, "longitude")
	if !okLat || !okLng {
		return GeofenceZone{}, false
	}
	radius, ok := fieldFloat(data, "radiusMeters")
	if !ok {
		radius = 100
	}
	name := fieldString(data, "name", "code")
	if name == "" {
		name = "Zone"
	}
	site := name
	if kind == "block" {
		site = fieldString(data, "site")
	}
	return GeofenceZone{
		Name: name, Kind: kind, Site: site, ID: id,
		Centre:  GeoPoint{lat, lng},
		RadiusM: math.Max(10, radius),
		Active:  !inactiveStatus.MatchString(fieldString(data, "status")),
	}, true
}

func parseWaypoints(raw string) []GeoPoint {
	var out []GeoPoint
	split := regexp.MustCompile(`[,\s]+`)
	for _, line := range regexp.MustCompile(`\n|;`).Split(raw, -1) {
		var parts []string
		for _, p := range split.Split(strings.TrimSpace(line), -1) {
			if p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) < 2 {
			continue
		}
		lat, err1 := strconv.ParseFloat(parts[0], 64)
		lng, err2 := strconv.ParseFloat(parts[1], 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, GeoPoint{lat, lng})
	}
	return out
}

// CorridorFromData reads a route corridor row of the HR module store.
func CorridorFromData(id string, data map[string]any) (RouteCorridor, bool) {
	pts := parseWaypoints(fieldString(data, "waypoints", "corridor"))
	if len(pts) < 2 {
		return RouteCorridor{}, false
	}
	width, ok := fieldFloat(data, "widthMeters")
	if !ok {
		width = 250
	}
	name := fieldString(data, "name", "code")
	if name == "" {
		name = "Route"
	}
	return RouteCorridor{
		Name: name, ID: id, WidthM: math.Max(20, width), Waypoints: pts,
		Active: !inactiveStatus.MatchString(fieldString(data, "status")),
	}, true
}

func intPtr(v float64) *int {
	n := int(math.Round(v))
	return &n
}

func verdict(name, kind string, distance, limit, accuracy float64, what string) GeofenceCheck {
	effective := math.Max(0, math.Round(distance)-math.Min(accuracy, 50))
	d := intPtr(distance)
	switch {
	case effective <= limit:
		return GeofenceCheck{Status: "Verified", Zone: name, ZoneKind: kind, DistanceM: d,
			Note: fmt.Sprintf("Inside %s %s (%d m of %.0f m).", name, what, *d, limit)}
	case effective <= limit*1.5:
		return GeofenceCheck{Status: "Flagged", Zone: name, ZoneKind: kind, DistanceM: d,
			Note: fmt.Sprintf("Near %s but outside the %.0f m %s (%d m away).", name, limit, what, *d)}
	default:
		return GeofenceCheck{Status: "Outside", Zone: name, ZoneKind: kind, DistanceM: d,
			Note: fmt.Sprintf("Outside all fences. Nearest: %s at %d m (%.0f m).", name, *d, limit)}
	}
}

func matchesName(want string, names ...string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	for _, n := range names {
		if want != "" && strings.ToLower(strings.TrimSpace(n)) == want {
			return true
		}
	}
	return false
}

// CheckPunchLocation applies the app's rule to one punch.
//
// site and route are what the person's staff record names (empty for none).
func CheckPunchLocation(p GeoPoint, accuracyM float64, zones []GeofenceZone, corridors []RouteCorridor, site, route string) GeofenceCheck {
	var mine []RouteCorridor
	if strings.TrimSpace(route) != "" {
		for _, c := range corridors {
			if c.Active && matchesName(route, c.Name, c.ID) {
				mine = append(mine, c)
			}
		}
	}
	var routeCheck *GeofenceCheck
	var routeDist float64
	if len(mine) > 0 {
		best, bestD := mine[0], math.Inf(1)
		for _, c := range mine {
			if d := distanceToPolylineM(p, c.Waypoints); d < bestD {
				best, bestD = c, d
			}
		}
		v := verdict(best.Name, "route", bestD, best.WidthM, accuracyM, "route corridor")
		if v.Allowed() {
			return v
		}
		routeCheck, routeDist = &v, bestD
	}

	var active []GeofenceZone
	for _, z := range zones {
		if !z.Active {
			continue
		}
		if strings.TrimSpace(site) != "" && !matchesName(site, z.Name, z.Site, z.ID) {
			continue
		}
		active = append(active, z)
	}
	if len(active) == 0 {
		if routeCheck != nil {
			return *routeCheck
		}
		note := "No active sites or blocks with coordinates are set up."
		if strings.TrimSpace(site) != "" {
			note = fmt.Sprintf("No active fence is set up for the site %q on this person's record.", site)
		}
		return GeofenceCheck{Status: "Outside", Note: note}
	}
	best, bestD := active[0], math.Inf(1)
	for _, z := range active {
		if d := haversineM(p, z.Centre); d < bestD {
			best, bestD = z, d
		}
	}
	siteCheck := verdict(best.Name, best.Kind, bestD, best.RadiusM, accuracyM, "fence")
	if siteCheck.Allowed() {
		return siteCheck
	}
	if routeCheck != nil && routeDist < bestD {
		return *routeCheck
	}
	return siteCheck
}

// PunchFences reads every site, block and route corridor HR has set up.
func (s *Store) PunchFences(ctx context.Context) ([]GeofenceZone, []RouteCorridor, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, module, data FROM erp_hr_module_records
		WHERE module IN ('sites', 'blocks')
		   OR (module = 'assets' AND COALESCE(data->>'_entity', '') IN ('', 'route-geofences'))`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var zones []GeofenceZone
	var corridors []RouteCorridor
	for rows.Next() {
		var id, module string
		var data map[string]any
		if err := rows.Scan(&id, &module, &data); err != nil {
			return nil, nil, err
		}
		switch module {
		case "sites":
			if z, ok := ZoneFromData(id, data, "site"); ok {
				zones = append(zones, z)
			}
		case "blocks":
			if z, ok := ZoneFromData(id, data, "block"); ok {
				zones = append(zones, z)
			}
		default:
			if c, ok := CorridorFromData(id, data); ok {
				corridors = append(corridors, c)
			}
		}
	}
	return zones, corridors, rows.Err()
}
