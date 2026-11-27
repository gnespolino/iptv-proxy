package fake

import (
	"strings"
	"time"
)

const separatorExternalURL = "http://external.example.invalid/separator.mp4"

// DeliveryMode configures how a fake live channel delivers MPEG-TS chunks.
type DeliveryMode struct {
	Burst        time.Duration // 0 = smooth (100ms chunks); >0 = accumulate and send every Burst
	InitialBurst time.Duration // 0 = default 8s; <0 = none; >0 = custom initial burst
	DropAfter    time.Duration // 0 = never drop
}

// LiveChannel describes a fake live TV stream.
type LiveChannel struct {
	ID, CategoryID, Name, EPGChannelID, Logo string
	BitrateKbps                              int // default 3000
	Mode                                     DeliveryMode
}

// Movie describes a fake VOD movie.
type Movie struct {
	ID, CategoryID, Name, Ext string
	Size                      int64
}

// Episode describes a fake series episode.
type Episode struct {
	ID             string
	Season, Number int
	Title, Ext     string
	Size           int64
}

// Series describes a fake TV series with episodes.
type Series struct {
	ID, CategoryID, Name, Cover string
	Episodes                    []Episode
}

// Category describes an Xtream category.
type Category struct {
	ID, Name string
}

// Catalog holds the fake provider's channels, movies, series, and optional XMLTV payload.
type Catalog struct {
	LiveCategories, VODCategories, SeriesCategories []Category
	Live                                            []LiveChannel
	Movies                                          []Movie
	Series                                          []Series
	XMLTV                                           []byte // nil = generated from live channels (1h programs over next 24h)
}

func isSeparatorChannel(ch LiveChannel) bool {
	return strings.HasPrefix(ch.Name, "----") && strings.HasSuffix(ch.Name, "----")
}

// DefaultCatalog returns a realistic test catalog with 3 categories per type,
// 20 live channels (including accented names and a "----Italia----" separator),
// 20 movies, and 3 series with 2 seasons each.
func DefaultCatalog() Catalog {
	liveCats := []Category{
		{ID: "1", Name: "Intrattenimento"},
		{ID: "2", Name: "Sport & Calcio"},
		{ID: "3", Name: "News & Società"},
	}
	vodCats := []Category{
		{ID: "10", Name: "Cinema Italiano"},
		{ID: "11", Name: "Azione & Sci-Fi"},
		{ID: "12", Name: "Commedie & Novità"},
	}
	seriesCats := []Category{
		{ID: "20", Name: "Drama"},
		{ID: "21", Name: "Crime & Mistero"},
		{ID: "22", Name: "Documentari"},
	}

	live := []LiveChannel{
		{ID: "999", CategoryID: "1", Name: "----Italia----", Logo: "http://external.example.invalid/sep.png"},
		{ID: "101", CategoryID: "1", Name: "Rai 1 HD", EPGChannelID: "rai1.it", Logo: "https://img.example.invalid/rai1.png", BitrateKbps: 3000},
		{ID: "102", CategoryID: "1", Name: "Rai 2 HD", EPGChannelID: "rai2.it", Logo: "https://img.example.invalid/rai2.png", BitrateKbps: 3000},
		{ID: "103", CategoryID: "1", Name: "Rai 3 HD", EPGChannelID: "rai3.it", Logo: "https://img.example.invalid/rai3.png", BitrateKbps: 3000},
		{ID: "104", CategoryID: "1", Name: "Canale 5 HD", EPGChannelID: "canale5.it", Logo: "https://img.example.invalid/canale5.png", BitrateKbps: 3000},
		{ID: "105", CategoryID: "1", Name: "Italia 1 HD", EPGChannelID: "italia1.it", Logo: "https://img.example.invalid/italia1.png", BitrateKbps: 3000},
		{ID: "106", CategoryID: "1", Name: "Rete 4 HD", EPGChannelID: "rete4.it", Logo: "https://img.example.invalid/rete4.png", BitrateKbps: 2500},
		{ID: "107", CategoryID: "1", Name: "La7 HD", EPGChannelID: "la7.it", Logo: "https://img.example.invalid/la7.png", BitrateKbps: 2500},
		{ID: "108", CategoryID: "1", Name: "TV8", EPGChannelID: "tv8.it", Logo: "https://img.example.invalid/tv8.png", BitrateKbps: 2500},
		{ID: "109", CategoryID: "1", Name: "Nove", EPGChannelID: "nove.it", Logo: "https://img.example.invalid/nove.png", BitrateKbps: 2500},
		{ID: "110", CategoryID: "2", Name: "Sky Sport Uno", EPGChannelID: "skysportuno.it", Logo: "https://img.example.invalid/skysport1.png", BitrateKbps: 3000, Mode: DeliveryMode{Burst: 5 * time.Second}},
		{ID: "111", CategoryID: "2", Name: "Sky Sport Calcio", EPGChannelID: "skysportcalcio.it", Logo: "https://img.example.invalid/skycalcio.png", BitrateKbps: 3000, Mode: DeliveryMode{Burst: 5 * time.Second}},
		{ID: "112", CategoryID: "2", Name: "Sky Sport F1", EPGChannelID: "skysportf1.it", Logo: "https://img.example.invalid/skyf1.png", BitrateKbps: 3000},
		{ID: "113", CategoryID: "2", Name: "Sportitalia", EPGChannelID: "sportitalia.it", Logo: "https://img.example.invalid/sportitalia.png", BitrateKbps: 2000},
		{ID: "114", CategoryID: "2", Name: "SuperTennis", EPGChannelID: "supertennis.it", Logo: "https://img.example.invalid/supertennis.png", BitrateKbps: 2000},
		{ID: "115", CategoryID: "3", Name: "Rai News 24", EPGChannelID: "rainews24.it", Logo: "https://img.example.invalid/rainews.png", BitrateKbps: 2000},
		{ID: "116", CategoryID: "3", Name: "Sky TG24", EPGChannelID: "skytg24.it", Logo: "https://img.example.invalid/skytg24.png", BitrateKbps: 2000},
		{ID: "117", CategoryID: "3", Name: "Città TV", EPGChannelID: "cittatv.it", Logo: "https://img.example.invalid/cittatv.png", BitrateKbps: 2000},
		{ID: "118", CategoryID: "3", Name: "Ètv Marche", EPGChannelID: "etvmarche.it", Logo: "https://img.example.invalid/etv.png", BitrateKbps: 2000},
		{ID: "119", CategoryID: "3", Name: "Arte & Più", EPGChannelID: "artepiu.it", Logo: "https://img.example.invalid/artepiu.png", BitrateKbps: 2500},
	}

	movies := []Movie{
		{ID: "201", CategoryID: "10", Name: "La Vita è Bella", Ext: "mp4", Size: 1024 * 1024},
		{ID: "202", CategoryID: "10", Name: "Nuovo Cinema Paradiso", Ext: "mkv", Size: 1536 * 1024},
		{ID: "203", CategoryID: "10", Name: "C'è Ancora Domani", Ext: "mp4", Size: 1024 * 1024},
		{ID: "204", CategoryID: "10", Name: "È Stata la Mano di Dio", Ext: "mp4", Size: 1024 * 1024},
		{ID: "205", CategoryID: "10", Name: "La Grande Bellezza", Ext: "mkv", Size: 2048 * 1024},
		{ID: "206", CategoryID: "10", Name: "Il Postino", Ext: "avi", Size: 768 * 1024},
		{ID: "207", CategoryID: "10", Name: "Perfetti Sconosciuti", Ext: "mp4", Size: 1024 * 1024},
		{ID: "208", CategoryID: "11", Name: "L'Ultimo Orizzonte", Ext: "mkv", Size: 1024 * 1024},
		{ID: "209", CategoryID: "11", Name: "Codice Zero", Ext: "mp4", Size: 1024 * 1024},
		{ID: "210", CategoryID: "11", Name: "Velocità Massima", Ext: "mp4", Size: 1024 * 1024},
		{ID: "211", CategoryID: "11", Name: "Missione Artica", Ext: "mkv", Size: 1536 * 1024},
		{ID: "212", CategoryID: "11", Name: "Più Forte del Destino", Ext: "mp4", Size: 1024 * 1024},
		{ID: "213", CategoryID: "11", Name: "Orbita Nera", Ext: "mkv", Size: 1024 * 1024},
		{ID: "214", CategoryID: "11", Name: "Segnale Perso", Ext: "avi", Size: 512 * 1024},
		{ID: "215", CategoryID: "12", Name: "Una Notte a Città del Capo", Ext: "mp4", Size: 1024 * 1024},
		{ID: "216", CategoryID: "12", Name: "Quo Vado?", Ext: "mp4", Size: 1024 * 1024},
		{ID: "217", CategoryID: "12", Name: "Benvenuti al Sud", Ext: "mp4", Size: 1024 * 1024},
		{ID: "218", CategoryID: "12", Name: "L'Ora Legale", Ext: "mkv", Size: 1024 * 1024},
		{ID: "219", CategoryID: "12", Name: "Tre Uomini e una Gamba", Ext: "avi", Size: 768 * 1024},
		{ID: "220", CategoryID: "12", Name: "Smetto Quando Voglio", Ext: "mp4", Size: 1024 * 1024},
	}

	series := []Series{
		{
			ID:         "301",
			CategoryID: "20",
			Name:       "L'Amica Geniale",
			Cover:      "https://img.example.invalid/amica.jpg",
			Episodes: []Episode{
				{ID: "1001", Season: 1, Number: 1, Title: "Le Bambole", Ext: "mp4", Size: 512 * 1024},
				{ID: "1002", Season: 1, Number: 2, Title: "I Soldi", Ext: "mp4", Size: 512 * 1024},
				{ID: "1003", Season: 2, Number: 1, Title: "Il Nuovo Cognome", Ext: "mp4", Size: 512 * 1024},
				{ID: "1004", Season: 2, Number: 2, Title: "Il Corpo", Ext: "mp4", Size: 512 * 1024},
			},
		},
		{
			ID:         "302",
			CategoryID: "21",
			Name:       "Città Segreta",
			Cover:      "https://img.example.invalid/citta.jpg",
			Episodes: []Episode{
				{ID: "1005", Season: 1, Number: 1, Title: "La Scoperta", Ext: "mkv", Size: 512 * 1024},
				{ID: "1006", Season: 1, Number: 2, Title: "Ombre nella Nebbia", Ext: "mkv", Size: 512 * 1024},
				{ID: "1007", Season: 2, Number: 1, Title: "Ritorno a Nord", Ext: "mkv", Size: 512 * 1024},
				{ID: "1008", Season: 2, Number: 2, Title: "La Verità", Ext: "mkv", Size: 512 * 1024},
			},
		},
		{
			ID:         "303",
			CategoryID: "22",
			Name:       "Meraviglie d'Italia",
			Cover:      "https://img.example.invalid/meraviglie.jpg",
			Episodes: []Episode{
				{ID: "1009", Season: 1, Number: 1, Title: "Venezia e la Laguna", Ext: "mp4", Size: 512 * 1024},
				{ID: "1010", Season: 1, Number: 2, Title: "Roma Barocca", Ext: "mp4", Size: 512 * 1024},
				{ID: "1011", Season: 2, Number: 1, Title: "Costiera Amalfitana", Ext: "mp4", Size: 512 * 1024},
				{ID: "1012", Season: 2, Number: 2, Title: "Dolomiti e Alpi", Ext: "mp4", Size: 512 * 1024},
			},
		},
	}

	return Catalog{
		LiveCategories:   liveCats,
		VODCategories:    vodCats,
		SeriesCategories: seriesCats,
		Live:             live,
		Movies:           movies,
		Series:           series,
	}
}
