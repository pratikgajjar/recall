package mask_test

import (
	"fmt"

	"github.com/pratikgajjar/recall/mask"
)

func ExampleText() {
	fmt.Println(mask.Text("connect to postgres://app:hT7qLw93ZbXk2Rv8@db.example.com/app", "***"))
	fmt.Println(mask.Text("fixed in 3f2a9c1e7b6d4f8a9c0e1d2b3a4f5c6d7e8f9a0b", "***"))
	// Output:
	// connect to postgres://app:***@db.example.com/app
	// fixed in 3f2a9c1e7b6d4f8a9c0e1d2b3a4f5c6d7e8f9a0b
}

func ExampleJSON() {
	fmt.Printf("%s\n", mask.JSON([]byte(`{"user":"ann","api_key":"hT7qLw93ZbXk2Rv8mN4p"}`), "***"))
	// Output: {"user":"ann","api_key":"***"}
}
