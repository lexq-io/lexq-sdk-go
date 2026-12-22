package lexq_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"

	lexq "github.com/lexq-io/lexq-sdk-go"
)

func ExampleExecute() {
	// Create one client and share it: its circuit breaker and connections belong to it.
	client, err := lexq.NewClient(os.Getenv("LEXQ_API_KEY"))
	if err != nil {
		log.Fatal(err)
	}

	result, err := lexq.Execute(context.Background(), client, "your-group-id",
		map[string]any{"paymentAmount": json.Number("150000"), "customerTier": "VIP"},
		// What your service does when the call fails: here, no discount.
		func(failed *lexq.Error) (json.Number, error) { return "0", nil })
	if err != nil {
		// The context was canceled, or an argument is out of range.
		log.Fatal(err)
	}
	decision, ok := result.Decision()
	if !ok {
		fmt.Printf("discount %s, because %v\n", result.Value, result.Err)
		return
	}
	// Here, a SET_FACT action of the group writes discount.
	fmt.Printf("discount %v, trace ID %s\n", decision.GeneratedVariables["discount"], decision.TraceID)
}
