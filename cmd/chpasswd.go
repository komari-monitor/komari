package cmd

import (
	"fmt"
	"os"

	"github.com/komari-monitor/komari/cmd/flags"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/spf13/cobra"
)

var (
	//Username    string
	NewPassword string
)

var ChpasswdCmd = &cobra.Command{
	Use:     "chpasswd",
	Short:   "Force change password",
	Long:    `Force change password`,
	Example: `komari chpasswd -p <password>`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if NewPassword == "" {
			return fmt.Errorf("new password is required")
		}
		if _, err := os.Stat(flags.DatabaseFile); err != nil {
			return err
		}
		user := &models.User{}
		if err := dbcore.Initialize(); err != nil {
			return err
		}
		if err := dbcore.GetDBInstance().First(user).Error; err != nil {
			return err
		}
		cmd.Println("Changing password for user:", user.Username)
		if err := accounts.ForceResetPassword(user.Username, NewPassword); err != nil {
			return err
		}

		if err := accounts.DeleteAllSessions(); err != nil {
			return fmt.Errorf("password changed but session revocation failed: %w", err)
		}

		cmd.Println("Password changed. Please restart the server to apply the changes.")
		return nil
	},
}

func init() {
	//ChpasswdCmd.PersistentFlags().StringVarP(&Username, "user", "u", "admin", "The username of the account to change password")
	ChpasswdCmd.PersistentFlags().StringVarP(&NewPassword, "password", "p", "", "New password")
	RootCmd.AddCommand(ChpasswdCmd)
}
