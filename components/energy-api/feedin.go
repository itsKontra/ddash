package energyapi

import (
	"context"
	"slices"
	"time"

	pb "github.com/itsKontra/ddash/components/energy-api/energyapipb"
)

// The monthly feed-in rates, one point a month at midnight in Vienna on
// its 1st: the rate in ct per kWh, and whether OeMAG published it (else
// it is an estimate).
var (
	rateCt        = series{measurement: "oemag", field: "ct", min: -100, max: 100}
	ratePublished = series{measurement: "oemag", field: "published", min: 0, max: 1}
)

// vienna is the zone the rates' months are counted in.
var vienna = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		panic(err) // time/tzdata is linked in
	}
	return loc
}()

// rate is what a kWh fed into the grid earns from at on, in €.
type rate struct {
	at        time.Time
	sell      float64
	estimated bool
}

// readRates reads the bucket's monthly rates, oldest first; none when the
// bucket has none.
func (c *component) readRates(ctx context.Context) ([]rate, error) {
	rows, err := c.db.query(ctx, flux(c.db.bucket, time.Unix(0, 0), c.now(), []series{rateCt, ratePublished}, reduce{bounded: true}))
	if err != nil {
		return nil, err
	}
	published := map[int64]bool{}
	for _, r := range rows {
		if r.field == ratePublished.field {
			published[r.at.Unix()] = r.value != 0
		}
	}
	var rates []rate
	for _, r := range rows {
		if r.field == rateCt.field {
			rates = append(rates, rate{at: r.at, sell: r.value / 100, estimated: !published[r.at.Unix()]})
		}
	}
	slices.SortFunc(rates, func(a, b rate) int { return a.at.Compare(b.at) })
	return rates, nil
}

// rateAt is the rate at t: its month's, else the last one before it, as
// an estimate. Before the first rate, or without any, it is the
// configured feed-in tariff.
func rateAt(rates []rate, t time.Time, configured float64) rate {
	i, found := slices.BinarySearchFunc(rates, t, func(r rate, t time.Time) int { return r.at.Compare(t) })
	if !found {
		i--
	}
	if i < 0 {
		return rate{sell: configured}
	}
	r := rates[i]
	if !t.Before(r.at.In(vienna).AddDate(0, 1, 0)) {
		r.estimated = true
	}
	return r
}

// feedIn adds up what a period's export earned, hour by hour.
type feedIn struct {
	kwh, revenue float64
	last         rate
	averaged     bool
	estimated    bool
}

// add counts an hour's export at its rate and returns what it earned.
func (f *feedIn) add(kwh float64, r rate) float64 {
	if kwh == 0 {
		return 0
	}
	if f.kwh != 0 && r.sell != f.last.sell {
		f.averaged = true
	}
	f.last = r
	f.estimated = f.estimated || r.estimated
	f.kwh += kwh
	f.revenue += kwh * r.sell
	return kwh * r.sell
}

// prices are the period's: its export's average rate, or without any
// export the rate at its end.
func (f *feedIn) prices(buy float64, end rate) *pb.Prices {
	if f.kwh == 0 {
		return &pb.Prices{Buy: buy, Sell: end.sell, SellEstimated: end.estimated}
	}
	p := &pb.Prices{Buy: buy, Sell: f.last.sell, SellAveraged: f.averaged, SellEstimated: f.estimated}
	if f.averaged {
		p.Sell = f.revenue / f.kwh
	}
	return p
}
