package cmd

import (
	"os"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/spf13/cobra"
	"gorm.io/gorm"
)

var Disable2FA = &cobra.Command{
	Use:   "disable-2fa",
	Short: "Force disable 2FA",
	Long:  `Force disable 2FA`,
	Run: func(cmd *cobra.Command, args []string) {
		db := dbcore.GetDBInstance()
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&models.User{}).Where("two_factor != ?", "").
				Updates(map[string]any{
					"two_factor":              "",
					"two_factor_enabled_at":   nil,
					"two_factor_last_used_at": nil,
					"two_factor_last_step":    0,
				}).Error; err != nil {
				return err
			}
			return tx.Where("1 = 1").Delete(&models.TwoFactorRecoveryCode{}).Error
		})
		if err != nil {
			cmd.Println("Error:", err)
			os.Exit(1)
		}
		cmd.Println("2FA has been disabled.")
		cmd.Println("Please restart the server to apply the changes.")
	},
}

func init() {
	RootCmd.AddCommand(Disable2FA)
}
