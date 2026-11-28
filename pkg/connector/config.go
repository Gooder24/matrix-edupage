package connector

import (
	_ "embed"
	"time"

	up "go.mau.fi/util/configupgrade"
)

//go:embed example-config.yaml
var ExampleConfig string

type Config struct {
	EduPageURL   string        `yaml:"edupage_url"`
	PollInterval time.Duration `yaml:"poll_interval"`
	RecentDays   int           `yaml:"recent_days"`
	InitialDays  int           `yaml:"initial_days"`
	SettleDays   int           `yaml:"settle_days"`
	Arrivals     bool          `yaml:"arrivals"`
	Meals        bool          `yaml:"meals"`
	MaxFileSize  int64         `yaml:"max_file_size"`
	Weft         WeftConfig    `yaml:"weft"`
}

// WeftConfig is the mode for Weft (github.com/Gooder24/weft), whose EduPage is one room: see weft.go.
type WeftConfig struct {
	Enabled bool `yaml:"enabled"`
	// CalendarURL is Weft's calendar service; upcoming tests go into its calendar "Testy". "" leaves it alone.
	CalendarURL string `yaml:"calendar_url"`
	// TimetableURL is the timetable backend asked to read EduPage again after a substitution notice; "" is off.
	TimetableURL   string `yaml:"timetable_url"`
	TimetableToken string `yaml:"timetable_token"`
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Str, "edupage_url")
	helper.Copy(up.Str|up.Int, "poll_interval")
	helper.Copy(up.Int, "recent_days")
	helper.Copy(up.Int, "initial_days")
	helper.Copy(up.Int, "settle_days")
	helper.Copy(up.Bool, "arrivals")
	helper.Copy(up.Bool, "meals")
	helper.Copy(up.Int, "max_file_size")
	helper.Copy(up.Bool, "weft", "enabled")
	helper.Copy(up.Str, "weft", "calendar_url")
	helper.Copy(up.Str, "weft", "timetable_url")
	helper.Copy(up.Str, "weft", "timetable_token")
}

func (ec *EduPageConnector) GetConfig() (string, any, up.Upgrader) {
	return ExampleConfig, &ec.Config, &up.StructUpgrader{
		SimpleUpgrader: up.SimpleUpgrader(upgradeConfig),
		Base:           ExampleConfig,
	}
}
