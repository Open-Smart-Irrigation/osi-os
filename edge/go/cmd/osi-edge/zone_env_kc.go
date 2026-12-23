package main

// The osi-crop-kc resolver (FAO-56, contract v2 A5). The table holds the
// numeric columns of docs/contracts/agronomy/crop-kc.json; a zero stage length
// is the catalogue's null. TestZoneEnvironmentSummaryCropTable compares them.

import (
	"math"
	"time"

	"osi-edge/internal/jsvalue"
)

type zoneEnvCrop struct {
	ini, mid, end                               float64
	initial, development, midSeason, lateSeason float64
}

var zoneEnvCrops = map[string]zoneEnvCrop{
	"broccoli":                  {0.7, 1.05, 0.95, 20, 30, 20, 10},
	"brussels_sprouts":          {0.7, 1.05, 0.95, 20, 30, 20, 10},
	"cabbage":                   {0.7, 1.05, 0.95, 20, 30, 20, 10},
	"carrot":                    {0.7, 1.05, 0.95, 30, 40, 60, 20},
	"cauliflower":               {0.7, 1.05, 0.95, 20, 30, 20, 10},
	"celery":                    {0.7, 1.05, 1, 25, 40, 45, 15},
	"garlic":                    {0.7, 1, 0.7, 15, 25, 70, 40},
	"lettuce":                   {0.7, 1, 0.95, 20, 30, 15, 10},
	"onion":                     {0.7, 1.05, 0.75, 15, 25, 70, 40},
	"onion_green":               {0.7, 1, 1, 25, 30, 10, 5},
	"onion_seed":                {0.7, 1.05, 0.8, 20, 45, 165, 45},
	"radish":                    {0.7, 0.9, 0.85, 5, 10, 15, 5},
	"spinach":                   {0.7, 1, 0.95, 20, 20, 15, 5},
	"eggplant":                  {0.6, 1.05, 0.9, 30, 45, 40, 25},
	"pepper":                    {0.6, 1.05, 0.9, 30, 35, 40, 20},
	"tomato":                    {0.6, 1.15, 0.7, 30, 40, 45, 30},
	"cantaloupe":                {0.5, 0.85, 0.6, 25, 35, 40, 20},
	"cucumber":                  {0.6, 1, 0.75, 20, 30, 40, 15},
	"cucumber_machine_harvest":  {0.5, 1, 0.9, 20, 30, 40, 15},
	"pumpkin":                   {0.5, 1, 0.8, 25, 35, 35, 25},
	"sweet_melon":               {0.5, 1.05, 0.75, 25, 35, 40, 20},
	"watermelon":                {0.4, 1, 0.75, 20, 30, 30, 30},
	"zucchini":                  {0.5, 0.95, 0.75, 20, 30, 25, 15},
	"cassava":                   {0.3, 0.8, 0.3, 20, 40, 90, 60},
	"cassava_year_2":            {0.3, 1.1, 0.5, 150, 40, 110, 60},
	"parsnip":                   {0.5, 1.05, 0.95, 30, 40, 60, 20},
	"potato":                    {0.5, 1.15, 0.75, 30, 35, 50, 30},
	"sugar_beet":                {0.35, 1.2, 0.7, 50, 40, 50, 40},
	"sweet_potato":              {0.5, 1.15, 0.65, 20, 30, 60, 40},
	"table_beet":                {0.5, 1.05, 0.95, 15, 25, 20, 10},
	"turnip":                    {0.5, 1.1, 0.95, 15, 25, 20, 10},
	"chickpea":                  {0.4, 1, 0.35, 20, 30, 60, 40},
	"dry_bean":                  {0.4, 1.15, 0.35, 20, 30, 40, 20},
	"faba_bean":                 {0.5, 1.15, 1.1, 15, 25, 35, 15},
	"faba_bean_dry":             {0.5, 1.15, 0.3, 90, 45, 40, 60},
	"garbanzo":                  {0.4, 1.15, 0.35, 20, 30, 60, 40},
	"green_bean":                {0.5, 1.05, 0.9, 20, 30, 30, 10},
	"green_gram":                {0.4, 1.05, 0.35, 20, 30, 30, 20},
	"groundnut":                 {0.4, 1.15, 0.6, 35, 45, 35, 25},
	"lentil":                    {0.4, 1.1, 0.3, 20, 30, 60, 40},
	"peas":                      {0.5, 1.15, 1.1, 15, 25, 35, 15},
	"peas_dry":                  {0.4, 1.15, 0.3, 15, 25, 35, 15},
	"soybean":                   {0.4, 1.15, 0.5, 20, 35, 60, 25},
	"artichoke":                 {0.5, 1, 0.95, 40, 40, 250, 30},
	"asparagus":                 {0.5, 0.95, 0.3, 90, 30, 200, 45},
	"mint":                      {0.6, 1.15, 1.1, 10, 20, 0, 0},
	"strawberry":                {0.4, 0.85, 0.75, 10, 20, 0, 0},
	"cotton":                    {0.35, 1.15, 0.7, 30, 50, 60, 55},
	"flax":                      {0.35, 1.1, 0.25, 25, 35, 50, 40},
	"sisal":                     {0.35, 0.4, 0.4, 0, 0, 0, 0},
	"castor_bean":               {0.35, 1.15, 0.55, 25, 40, 65, 50},
	"rapeseed":                  {0.35, 1.15, 0.35, 25, 35, 55, 30},
	"safflower":                 {0.35, 1.15, 0.25, 25, 35, 55, 30},
	"sesame":                    {0.35, 1.1, 0.25, 20, 30, 40, 20},
	"sunflower":                 {0.35, 1.15, 0.35, 25, 35, 45, 25},
	"barley":                    {0.3, 1.15, 0.25, 20, 25, 60, 30},
	"maize":                     {0.3, 1.2, 0.35, 30, 40, 50, 30},
	"maize_sweet":               {0.3, 1.15, 1.05, 20, 25, 25, 10},
	"millet":                    {0.3, 1, 0.3, 20, 30, 55, 35},
	"oats":                      {0.3, 1.15, 0.25, 20, 25, 60, 30},
	"rice":                      {1.05, 1.2, 0.9, 30, 30, 60, 30},
	"sorghum":                   {0.3, 1, 0.55, 20, 35, 40, 30},
	"sorghum_sweet":             {0.3, 1.2, 1.05, 20, 35, 40, 30},
	"wheat":                     {0.3, 1.15, 0.25, 20, 25, 60, 30},
	"winter_wheat":              {0.7, 1.15, 0.25, 30, 140, 40, 30},
	"winter_wheat_frozen":       {0.4, 1.15, 0.25, 160, 75, 75, 25},
	"alfalfa":                   {0.4, 1.2, 1.15, 10, 30, 25, 10},
	"alfalfa_averaged":          {0.4, 0.95, 0.9, 10, 30, 0, 0},
	"alfalfa_seed":              {0.4, 0.5, 0.5, 10, 30, 0, 0},
	"bermuda":                   {0.55, 1, 0.85, 10, 15, 75, 35},
	"bermuda_seed":              {0.35, 0.9, 0.65, 10, 25, 35, 35},
	"clover_hay":                {0.4, 0.9, 0.85, 10, 30, 0, 0},
	"clover_hay_cutting":        {0.4, 1.15, 1.1, 10, 30, 25, 10},
	"grass":                     {0.9, 1, 1, 10, 20, 0, 0},
	"pasture_extensive":         {0.3, 0.75, 0.75, 10, 20, 0, 0},
	"pasture_rotated":           {0.4, 0.85, 0.85, 10, 20, 0, 0},
	"ryegrass_hay":              {0.95, 1.05, 1, 10, 20, 0, 0},
	"sudan_grass":               {0.5, 0.9, 0.85, 25, 25, 0, 0},
	"sudan_grass_cutting":       {0.5, 1.15, 1.1, 25, 25, 15, 10},
	"turf_cool":                 {0.9, 0.95, 0.95, 10, 20, 0, 0},
	"turf_warm":                 {0.8, 0.85, 0.85, 10, 20, 0, 0},
	"sugarcane":                 {0.4, 1.25, 0.75, 35, 60, 190, 120},
	"banana":                    {0.5, 1.1, 1, 120, 90, 120, 60},
	"banana_year_2":             {1, 1.2, 1.1, 120, 60, 180, 5},
	"cocoa":                     {1, 1.05, 1.05, 0, 0, 0, 0},
	"coffee":                    {0.9, 0.95, 0.95, 0, 0, 0, 0},
	"coffee_with_weeds":         {1.05, 1.1, 1.1, 0, 0, 0, 0},
	"date_palm":                 {0.9, 0.95, 0.95, 0, 0, 0, 0},
	"mango":                     {0.6, 1.05, 0.75, 0, 0, 0, 0},
	"palm":                      {0.95, 1, 1, 0, 0, 0, 0},
	"papaya":                    {0.6, 1.05, 0.9, 0, 0, 0, 0},
	"pineapple":                 {0.5, 0.3, 0.3, 60, 120, 600, 10},
	"pineapple_grass_cover":     {0.5, 0.5, 0.5, 60, 120, 600, 10},
	"rubber":                    {0.95, 1, 1, 0, 0, 0, 0},
	"tea":                       {0.95, 1, 1, 0, 0, 0, 0},
	"tea_shaded":                {1.1, 1.15, 1.15, 0, 0, 0, 0},
	"berries":                   {0.3, 1.05, 0.5, 20, 70, 90, 30},
	"blueberry":                 {0.4, 0.85, 0.6, 20, 70, 90, 30},
	"grapes_table":              {0.3, 0.85, 0.45, 20, 50, 90, 20},
	"grapevine":                 {0.3, 0.7, 0.45, 30, 60, 40, 80},
	"hops":                      {0.3, 1.05, 0.85, 25, 40, 80, 10},
	"raspberry":                 {0.4, 1.05, 0.85, 20, 70, 90, 30},
	"almond":                    {0.4, 0.9, 0.65, 30, 50, 130, 30},
	"apple":                     {0.45, 0.95, 0.7, 20, 70, 90, 30},
	"apple_cover_frost":         {0.5, 1.2, 0.95, 20, 70, 90, 30},
	"apple_cover_no_frost":      {0.8, 1.2, 0.85, 20, 70, 90, 30},
	"apple_no_cover_no_frost":   {0.6, 0.95, 0.75, 20, 70, 90, 30},
	"apricot":                   {0.45, 0.9, 0.65, 20, 70, 90, 30},
	"avocado":                   {0.6, 0.85, 0.75, 60, 90, 120, 95},
	"cherry":                    {0.45, 0.95, 0.7, 20, 70, 90, 30},
	"citrus":                    {0.7, 0.65, 0.7, 60, 90, 120, 95},
	"citrus_20_cover":           {0.85, 0.85, 0.85, 60, 90, 120, 95},
	"citrus_20_no_cover":        {0.5, 0.45, 0.55, 60, 90, 120, 95},
	"citrus_50_cover":           {0.8, 0.8, 0.8, 60, 90, 120, 95},
	"citrus_50_no_cover":        {0.65, 0.6, 0.65, 60, 90, 120, 95},
	"citrus_70_cover":           {0.75, 0.7, 0.75, 60, 90, 120, 95},
	"conifer":                   {1, 1, 1, 0, 0, 0, 0},
	"fig":                       {0.5, 1.15, 0.85, 20, 70, 90, 30},
	"hazelnut":                  {0.45, 1.05, 0.65, 20, 70, 90, 30},
	"kiwi":                      {0.4, 1.05, 1.05, 20, 70, 90, 30},
	"olive":                     {0.65, 0.7, 0.7, 30, 90, 60, 90},
	"peach":                     {0.45, 0.9, 0.65, 20, 70, 90, 30},
	"peach_cover_frost":         {0.5, 1.15, 0.9, 20, 70, 90, 30},
	"peach_cover_no_frost":      {0.8, 1.15, 0.85, 20, 70, 90, 30},
	"peach_no_cover_no_frost":   {0.55, 0.9, 0.65, 20, 70, 90, 30},
	"pear":                      {0.45, 0.95, 0.7, 20, 70, 90, 30},
	"pecan":                     {0.5, 1.1, 0.65, 20, 70, 90, 30},
	"pistachio":                 {0.4, 1.1, 0.45, 20, 60, 30, 40},
	"plum":                      {0.45, 0.9, 0.65, 20, 70, 90, 30},
	"pomegranate":               {0.5, 0.9, 0.75, 20, 70, 90, 30},
	"walnut":                    {0.5, 1.1, 0.65, 20, 10, 130, 30},
	"cattails_frost":            {0.3, 1.2, 0.3, 10, 30, 80, 20},
	"cattails_no_frost":         {0.6, 1.2, 0.6, 180, 60, 90, 35},
	"reed_swamp_moist_soil":     {0.9, 1.2, 0.7, 10, 30, 80, 20},
	"reed_swamp_standing_water": {1, 1.2, 1, 10, 30, 80, 20},
	"short_vegetation_wetland":  {1.05, 1.1, 1.1, 180, 60, 90, 35},
}

var zoneEnvLegacyStages = map[string]string{
	"initial": "initial", "development": "development", "mid_season": "mid_season", "late_season": "late_season", "dormancy": "dormancy",
	"budbreak": "initial", "bud_break": "initial",
	"fruitset": "development", "cell_division": "development", "cell_expansion": "development",
	"veraison": "mid_season", "fruit_maturation": "mid_season",
	"harvest": "late_season", "post_harvest": "late_season",
}

type zoneEnvKc struct {
	kc                                    float64
	source                                string
	cropID, stage, stageDay, stageOverrun jsvalue.Value
}

func zoneEnvResolveKc(cropType, phenologicalStage, startedOn jsvalue.Value, date string) zoneEnvKc {
	round2 := func(n float64) float64 { return zoneEnvRounded(n, 2) }
	stage := zoneEnvLegacyStages[jsvalue.Lower(zoneEnvString(phenologicalStage))]
	id := jsvalue.Lower(zoneEnvString(cropType))
	crop, known := zoneEnvCrops[id]
	out := zoneEnvKc{source: "fao56_crop", cropID: jsvalue.Str(id), stage: jsvalue.Str(stage), stageDay: jsvalue.Nil(), stageOverrun: jsvalue.Nil()}
	if stage == "" {
		out.stage = jsvalue.Nil()
	}
	if !known {
		heuristic := map[string]float64{"initial": 0.45, "development": 0.70, "mid_season": 0.90, "late_season": 0.60, "dormancy": 0.25, "": 0.75}
		out.kc, out.source, out.cropID = heuristic[stage], "heuristic_phenology", jsvalue.Nil()
		return out
	}
	var length float64
	switch stage {
	case "":
		out.kc, out.source = round2(crop.mid), "fao56_crop_stage_unset"
		return out
	case "initial":
		out.kc, length = crop.ini, crop.initial
	case "development":
		out.kc, length = crop.mid, crop.development
	case "mid_season":
		out.kc, length = crop.mid, crop.midSeason
	case "late_season":
		out.kc, length = crop.end, crop.lateSeason
	case "dormancy":
		out.kc = 0.25
		return out
	}
	out.kc = round2(out.kc)
	start, startErr := time.Parse("2006-01-02", zoneEnvOr(startedOn, jsvalue.Str("")).MustString())
	day, dayErr := time.Parse("2006-01-02", date)
	// The contract refuses the years 0-99.
	if length == 0 || startErr != nil || dayErr != nil || start.Year() < 100 || day.Year() < 100 {
		return out
	}
	elapsed := float64((day.Unix() - start.Unix()) / 86400)
	out.stageDay = jsvalue.Num(elapsed + 1)
	out.stageOverrun = jsvalue.Bool(elapsed+1 > length)
	previous, next := crop.ini, crop.mid
	if stage == "late_season" {
		previous, next = crop.mid, crop.end
	}
	if stage == "development" || stage == "late_season" {
		progress := math.Min(1, math.Max(0, (elapsed+1)/length))
		out.kc, out.source = round2(previous+float64(progress*(next-previous))), "fao56_curve"
	}
	return out
}
