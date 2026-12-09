package buildah

import (
	"encoding/json"
	"testing"
)

func TestWorkerRequestsPreserveStreamStdin(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, request := range []any{
			planWorkerRequest{workerExecutionOptions: workerExecutionOptions{StreamStdin: stream}},
			stageWorkerRequest{workerExecutionOptions: workerExecutionOptions{StreamStdin: stream}},
		} {
			data, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			var decoded workerExecutionOptions
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.planOptions().StreamStdin != stream {
				t.Fatalf("%T lost streamed stdin intent", request)
			}
		}
	}
}
