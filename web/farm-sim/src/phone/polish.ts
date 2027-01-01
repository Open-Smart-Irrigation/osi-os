import type {i18n as I18n} from 'i18next';

const copy: Record<string, Record<string, string>> = {
  common: {
    cancel: 'Anuluj', close: 'Zamknij', loading: 'Wczytywanie…', retry: 'Spróbuj ponownie',
    delete: 'Usuń', na: 'Brak danych', adminOnly: 'Tylko administrator', readOnly: 'Tylko do odczytu',
    'farmSim.game_refused': 'Ta czynność jest niedostępna w grze.',
    'farmSim.game_tier': 'Ta czynność wymaga wyższego poziomu OSI.',
    'farmSim.flowMeterHeading': 'Przepływomierz',
  },
  dashboard: {
    welcome: 'Witaj, {{username}}', add: 'Dodaj', settings: 'Ustawienia', title: 'OSI OS', data: 'Dane', network: 'Sieć', journal: 'Dziennik', account: 'Konto',
    loading: 'Wczytywanie panelu…', failedToLoad: 'Nie udało się wczytać danych',
    irrigationZones: 'Strefy nawadniania', soilSensors: 'Czujniki glebowe', smartValves: 'Zawory',
    'tabs.zones': 'Strefy', 'tabs.data': 'Dane', 'tabs.journal': 'Dziennik',
    'header.menu': 'Menu', 'header.primaryNavigation': 'Menu główne',
  },
  devices: {
    'zone.configure': 'Ustawienia strefy', 'zone.devicesInZone': 'Urządzenia w strefie', 'zone.data': 'Dane',
    'zone.water.rainToday': 'Dzisiejszy opad', 'zone.water.measured': 'Nawadnianie zmierzone w grze',
    'zone.water.subtitle': 'Dzisiejszy opad · Nawadnianie zmierzone w grze',
    'zone.water.drivenByBalance': 'Dobierz dawkę do bilansu wodnego.',
    'environment.sectionTitle': 'Warunki na polu',
    'environment.loading': 'Wczytywanie pomiarów…',
    'environment.loadFailed': 'Nie udało się wczytać pomiarów', 'environment.noData': 'Brak pomiarów',
    'environment.tabs.soil': 'Gleba', 'environment.tabs.water': 'Woda', 'environment.tabs.sensors': 'Czujniki',
    'environment.tabs.weather': 'Pogoda', 'environment.tabs.agronomic': 'Uprawa',
    'environment.water.balance': 'Bilans wodny · Dobierz dawkę do bilansu',
    'environment.water.measuredIrrigationToday': 'Dzisiejsze zmierzone nawadnianie',
    'environment.description.weatherConditions': 'Warunki pogodowe w grze (wartości poglądowe)',
    'environment.source.open_meteo': 'Pogoda w grze', 'environment.source.meteoswiss': 'Pogoda w grze',
    'environment.water.attribution.open_meteo': 'Opady pochodzą z prognozy w grze. Dzisiejsza karta uwzględnia pozostałe godziny. Szanse opadu i temperatury są poglądowe.',
    'environment.water.et0Tier.provider_open_meteo': 'Pogoda w grze',
    'environment.water.et0Tier.provider_meteoswiss': 'Pogoda w grze',
    'environment.water.et0Tier.open_meteo_daily': 'Pogoda w grze, dobowe FAO-56',
    'environment.water.stationCredit': 'Źródło: pogoda w grze',
    'environment.water.computedBy.cloud': 'ET0 z symulowanej pogody',
    'environment.cache.live': 'Pogoda w grze',
    'irrigationOutcomes.empty': 'W tym przebiegu gry nie zapisano cykli podlewania.',
    'stregaValve.status': 'Stan', 'stregaValve.open': 'Otwarty', 'stregaValve.closed': 'Zamknięty',
    'stregaValve.opening': 'Otwieranie', 'stregaValve.closing': 'Zamykanie',
    'stregaValve.confirmOpen': 'Potwierdź otwarcie na {{minutes}} min',
    'stregaValve.openFor': 'Otwórz na {{minutes}} min', 'stregaValve.durationMin': 'Czas (min)',
    'stregaValve.quickAction': 'Sterowanie ręczne', 'stregaValve.actionOpen': 'Otwórz',
    'stregaValve.actionClose': 'Zamknij', 'stregaValve.cancelQueuedOpen': 'Anuluj otwarcie w kolejce',
    'stregaValve.todayLiters': 'Dzisiejsza ilość wody', 'stregaValve.measured': 'Zmierzone',
    'stregaValve.estimated': 'Szacowane', 'stregaValve.settings': 'Ustawienia zaworu',
    'schedule.irrigationSchedule': 'Podlewanie według pomiaru', 'schedule.triggerMethod': 'Metoda wyzwalania',
    'schedule.methodSwt': 'Napięcie wody w glebie', 'schedule.sensor': 'Czujnik',
    'schedule.irrigateWhen': 'Podlewaj, gdy {{sensor}} przekroczy {{value}} kPa',
    'schedule.durationMin': 'Czas (min)', 'schedule.thresholdKpa': 'Próg (kPa)',
    'schedule.enabled': 'Włączone', 'schedule.on': 'Wł.', 'schedule.off': 'Wył.',
    'schedule.saveSchedule': 'Zapisz ustawienia', 'schedule.saved': 'Zapisano',
    'schedule.soilWaterTension1': 'Napięcie wody · czujnik 1',
    'schedule.soilWaterTension2': 'Napięcie wody · czujnik 2',
    'advancedSchedule.tabScheduling': 'Planowanie', 'advancedSchedule.tabAnalysis': 'Analiza',
    'advancedSchedule.sectionScheduleParameters': 'Parametry podlewania',
  },
  valves: {
    title: 'Zawory', irrigationPolicy: 'Reguły podlewania', irrigationPreference: 'Ustawienia podlewania',
    open: 'Otwórz', schedule: 'Harmonogram', cancel: 'Anuluj', more: 'Więcej',
    empty: 'Brak zaworów', nextRun: 'Następne podlewanie', remaining: 'Pozostało',
    noSchedule: 'Brak harmonogramu', settings: 'Ustawienia', overview: 'Przegląd',
    'state.open': 'Otwarty', 'state.closed': 'Zamknięty',
  },
};

export function applyPolishPhone(instance: I18n): void {
  // The embedded OSI demo retains its English fallback for specialist screens.
  for (const [namespace, entries] of Object.entries(copy)) {
    for (const [key, text] of Object.entries(entries)) {
      instance.addResource('en', namespace, key, text, {silent: true});
    }
  }
}
