package dockercli

import "testing"

const (
	firstAddress  = "0000:03:00.0"
	secondAddress = "0000:0a:00.0"
	firstCard     = "gpu\tcard0|0x1002|0x73df|amdgpu|Navi 22|" + firstAddress + "\n"
	secondCard    = "gpu\tcard1|0x1002|0x73df|amdgpu|Navi 22|" + secondAddress + "\n"
	// The audit's two lines, as a probe from before the address was carried
	// printed them, and as it prints them now.
	coolEdgeUnaddressed = "hwmon\tamdgpu|edge|41000\n"
	hotEdgeUnaddressed  = "hwmon\tamdgpu|edge|70000\n"
	coolEdgeOfFirst     = "hwmon\tamdgpu|edge|41000|" + firstAddress + "\n"
	hotEdgeOfSecond     = "hwmon\tamdgpu|edge|70000|" + secondAddress + "\n"
)

func temperaturesByCard(probe string) map[string]float64 {
	temperatures := map[string]float64{}
	for _, gpu := range ParseMachineProbe(probe).GPUs {
		temperatures[gpu.Card] = gpu.TempC
	}
	return temperatures
}

// MACH-D: two cards on one driver were both given the first of the driver's
// readings from the global sweep, so both showed 41°C and the 70°C one was on
// neither tile.
func TestEachOfTwoCardsOnOneDriverGetsTheReadingOfItsOwnAddress(t *testing.T) {
	for what, sweep := range map[string]string{
		"cooler first": coolEdgeOfFirst + hotEdgeOfSecond,
		"hotter first": hotEdgeOfSecond + coolEdgeOfFirst,
	} {
		t.Run(what, func(t *testing.T) {
			temperatures := temperaturesByCard(firstCard + secondCard + sweep)
			if temperatures["card0"] != 41 || temperatures["card1"] != 70 {
				t.Errorf("the readings are on the wrong cards: %v", temperatures)
			}
		})
	}
}

func TestACardWhoseAddressNoLineCarriesStaysWithoutAReading(t *testing.T) {
	temperatures := temperaturesByCard(firstCard + secondCard + hotEdgeOfSecond)
	if temperatures["card1"] != 70 {
		t.Errorf("card1 did not get its own reading: %v", temperatures)
	}
	if temperatures["card0"] != 0 {
		t.Errorf("card0 was given card1's reading: %v", temperatures)
	}
}

func TestLinesWithoutAnAddressAreNotSharedBetweenTwoCardsOnOneDriver(t *testing.T) {
	for what, sweep := range map[string]string{
		"cooler first": coolEdgeUnaddressed + hotEdgeUnaddressed,
		"hotter first": hotEdgeUnaddressed + coolEdgeUnaddressed,
	} {
		t.Run(what, func(t *testing.T) {
			temperatures := temperaturesByCard(firstCard + secondCard + sweep)
			if temperatures["card0"] != 0 || temperatures["card1"] != 0 {
				t.Errorf("a reading that names no card was put on a card: %v", temperatures)
			}
		})
	}
}

func TestACardsOwnReadingIsKeptWhateverTheSweepHolds(t *testing.T) {
	probe := firstCard + secondCard + "gpu.sensor\tcard1|temp|72000\n" + coolEdgeOfFirst + hotEdgeOfSecond
	temperatures := temperaturesByCard(probe)
	if temperatures["card1"] != 72 {
		t.Errorf("card1 lost the reading of its own subtree: %v", temperatures)
	}
	if temperatures["card0"] != 41 {
		t.Errorf("card0 did not get the reading of its address: %v", temperatures)
	}
}

func TestTheOnlyCardOnADriverTakesItsReadingFromTheSweep(t *testing.T) {
	if temperatures := temperaturesByCard(firstCard + coolEdgeUnaddressed); temperatures["card0"] != 41 {
		t.Errorf("a single card did not get its driver's reading from a line without an address: %v", temperatures)
	}
	withoutAnAddress := "gpu\tcard0|0x1002|0x73df|amdgpu|Navi 22\n"
	if temperatures := temperaturesByCard(withoutAnAddress + coolEdgeOfFirst); temperatures["card0"] != 41 {
		t.Errorf("a single card with no recorded address did not get its driver's reading: %v", temperatures)
	}

	other := "gpu\tcard1|0x8086|0x3e9b|i915|UHD Graphics 630|0000:00:02.0\n"
	mixed := temperaturesByCard(firstCard + other + "hwmon\ti915|pkg|55000|0000:00:02.0\n" + coolEdgeOfFirst)
	if mixed["card0"] != 41 || mixed["card1"] != 55 {
		t.Errorf("two cards on two drivers did not each get their own: %v", mixed)
	}
}

func TestACardIsNotGivenAnotherDevicesReading(t *testing.T) {
	temperatures := temperaturesByCard(firstCard + "hwmon\tcoretemp|Package id 0|48000|coretemp.0\n" + hotEdgeOfSecond)
	if temperatures["card0"] != 0 {
		t.Errorf("a card was given the reading of another driver or another address: %v", temperatures)
	}
}

func TestTheSensorsListStillReadsALineThatCarriesAnAddress(t *testing.T) {
	sensors := ParseMachineProbe("hwmon\tcoretemp|Package id 0|48000|coretemp.0\n").Sensors
	if len(sensors) != 1 || sensors[0].Celsius != 48 {
		t.Errorf("the sensors list read %+v from a line with an address", sensors)
	}
}
