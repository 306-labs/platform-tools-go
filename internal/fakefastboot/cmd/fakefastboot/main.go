// fakefastboot runs the fake bootloader standalone, for trying the tools without hardware.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/306-labs/platform-tools-go/internal/fakefastboot"
)

func main() {
	maxDownload := flag.Int64("max-download", 256<<20, "advertised max-download-size in bytes")
	dump := flag.String("dump", "", "directory to write <partition>.img into after each flash")
	userspace := flag.Bool("userspace", false, "act as fastbootd: logical partitions and fetch")
	dynamic := flag.String("dynamic", "", "comma-separated logical partitions; start in the bootloader and enter fastbootd on reboot-fastboot")
	verbose := flag.Bool("v", false, "print each command received")
	flag.Parse()
	o := fakefastboot.Options{MaxDownload: *maxDownload, Userspace: *userspace}
	if *dynamic != "" {
		o.Dynamic = strings.Split(*dynamic, ",")
	}
	if *verbose {
		o.OnCommand = func(cmd string) { fmt.Println("<", cmd) }
	}
	if *dump != "" {
		o.OnFlash = func(part string, contents []byte) {
			if err := os.WriteFile(filepath.Join(*dump, part+".img"), contents, 0o644); err != nil {
				fmt.Fprintln(os.Stderr, "fakefastboot:", err)
			}
		}
	}
	d, err := fakefastboot.Start(o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakefastboot:", err)
		os.Exit(1)
	}
	fmt.Println(d.Addr())
	select {}
}
