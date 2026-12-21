// T10専用の観測器。接続と要求の処理は独立に計測できるようにする。
package main

import (
	"NyanQL/tools/sqlserver-t10/observer"
	"os"
)

func main() {
	if !observer.Run() {
		os.Exit(1)
	}
}
