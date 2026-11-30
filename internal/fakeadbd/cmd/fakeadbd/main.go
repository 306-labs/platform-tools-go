// fakeadbd runs the fake device standalone, for trying the tools without hardware.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/306-labs/platform-tools-go/internal/fakeadbd"
)

func main() {
	root := flag.String("root", "", "directory served as / over sync")
	requireAuth := flag.Bool("auth", false, "require key authentication")
	sideload := flag.Bool("sideload", false, "act as recovery in sideload mode; prints the sha256 of each package received")
	flag.Parse()
	if *root == "" && !*sideload {
		fmt.Fprintln(os.Stderr, "fakeadbd: -root or -sideload is required")
		os.Exit(2)
	}
	d, err := fakeadbd.Start(fakeadbd.Options{Root: *root, RequireAuth: *requireAuth, AutoAccept: true, Sideload: *sideload})
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakeadbd:", err)
		os.Exit(1)
	}
	fmt.Println(d.Addr())
	var seen [32]byte
	for ; ; time.Sleep(200 * time.Millisecond) {
		if sum, size := d.SideloadSum(); size > 0 && sum != seen {
			seen = sum
			fmt.Printf("%x  %d bytes\n", sum, size)
		}
	}
}
