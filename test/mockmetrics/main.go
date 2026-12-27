// Command mockmetrics answers Prometheus instant queries and Datadog timeseries
// queries with one adjustable value, so the e2e suite can drive feedback signals.
//
//	POST /value?v=0.9   set the value returned by both APIs
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
)

func main() {
	var (
		mu    sync.Mutex
		value = 0.0
	)
	current := func() float64 { mu.Lock(); defer mu.Unlock(); return value }

	http.HandleFunc("/value", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fmt.Fprintln(w, current())
			return
		}
		v, err := strconv.ParseFloat(r.URL.Query().Get("v"), 64)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		value = v
		mu.Unlock()
		log.Printf("value set to %v", v)
	})
	http.HandleFunc("/api/v1/query", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "vector",
				"result": []any{map[string]any{
					"metric": map[string]string{},
					"value":  []any{float64(time.Now().Unix()), strconv.FormatFloat(current(), 'f', -1, 64)},
				}},
			},
		})
	})
	http.HandleFunc("/api/v2/query/timeseries", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("DD-API-KEY") == "" || r.Header.Get("DD-APPLICATION-KEY") == "" {
			http.Error(w, `{"errors":["missing credentials"]}`, http.StatusForbidden)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"type": "timeseries_response",
				"attributes": map[string]any{
					"times":  []int64{time.Now().UnixMilli()},
					"values": [][]float64{{current()}},
				},
			},
		})
	})
	log.Fatal(http.ListenAndServe(":9090", nil))
}
