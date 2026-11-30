// pdf-check validates the packaged creditor template/fonts as the runtime
// user during the image build. It uses synthetic data and needs no database.
package main

import (
	"bytes"
	"fmt"
	"os"

	pdfcpu "github.com/pdfcpu/pdfcpu/pkg/api"

	"ta-payment-back/internal/pdfgen"
)

func main() {
	// Match main.go: nobody must not need a writable home/config directory.
	pdfcpu.DisableConfigDir()
	body, err := pdfgen.FillCreditor(pdfgen.CreditorInput{
		TemplatePath: "assets/creditor_form_template.pdf",
		FontDir:      "assets/fonts",
		Data: pdfgen.CreditorData{
			Prefix: "นาย", FullName: "ทดสอบ ระบบ", AccountName: "ทดสอบ ระบบ",
			NationalID: "1234567890123", AccountNo: "1234567890",
			BankName: "ธนาคารทดสอบ", Branch: "สาขาทดสอบ",
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "creditor PDF runtime check:", err)
		os.Exit(1)
	}
	if !bytes.HasPrefix(body, []byte("%PDF-")) || len(body) < 10_000 {
		fmt.Fprintln(os.Stderr, "creditor PDF runtime check: invalid or incomplete PDF")
		os.Exit(1)
	}
	fmt.Printf("creditor PDF runtime check passed (uid=%d, %d bytes)\n", os.Getuid(), len(body))
}
