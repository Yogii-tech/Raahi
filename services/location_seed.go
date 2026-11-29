package services

import "time"

// CuratedRegionalLocations returns the baseline Uttarakhand, Kumaon, Garhwal,
// and North India corridor places used to seed Elasticsearch and the in-memory fuzzy fallback.
func CuratedRegionalLocations() []*LocationDocument {
	now := time.Now().UTC().Format(time.RFC3339)
	defaultRoles := []string{"passenger", "driver", "parceller", "user"}
	defaultFields := []string{"pickup", "dropoff"}

	type seedEntry struct {
		name       string
		subtitle   string
		district   string
		state      string
		placeType  string
		lat        float64
		lon        float64
		aliases    []string
		popularity float64
	}

	entries := []seedEntry{
		{"Bageshwar", "Bageshwar, Uttarakhand, India", "Bageshwar", "Uttarakhand", "town", 29.8370, 79.7713, []string{"Bageshwar Bus Stand", "Saryu Bagar", "Bagnath"}, 95},
		{"Haldwani", "Nainital, Uttarakhand, India", "Nainital", "Uttarakhand", "city", 29.2183, 79.5130, []string{"Haldwani Bus Stand", "Haldwani Railway Station", "Haldwani ISBT"}, 98},
		{"Almora", "Almora, Uttarakhand, India", "Almora", "Uttarakhand", "town", 29.5971, 79.6591, []string{"Almora Mall Road", "Almora Bus Stand", "Lala Bazar"}, 92},
		{"Nainital", "Nainital, Uttarakhand, India", "Nainital", "Uttarakhand", "town", 29.3919, 79.4542, []string{"Tallital", "Mallital", "Naini Lake"}, 90},
		{"Kathgodam", "Nainital, Uttarakhand, India", "Nainital", "Uttarakhand", "town", 29.2683, 79.5469, []string{"Kathgodam Railway Station", "KGM"}, 88},
		{"Dehradun", "Dehradun, Uttarakhand, India", "Dehradun", "Uttarakhand", "city", 30.3165, 78.0322, []string{"ISBT Dehradun", "Dehradun Railway Station", "DDN", "Clock Tower Dehradun"}, 96},
		{"Rishikesh", "Dehradun, Uttarakhand, India", "Dehradun", "Uttarakhand", "town", 30.0869, 78.2676, []string{"Tapovan", "Lakshman Jhula", "AIIMS Rishikesh", "Rishikesh Bus Stand"}, 91},
		{"Haridwar", "Haridwar, Uttarakhand, India", "Haridwar", "Uttarakhand", "city", 29.9457, 78.1642, []string{"Har Ki Pauri", "Haridwar Junction", "Haridwar Bus Stand"}, 91},
		{"Kotdwar", "Pauri Garhwal, Uttarakhand, India", "Pauri Garhwal", "Uttarakhand", "town", 29.7464, 78.5231, []string{"Kotdwara", "Kotdwar Bus Stand"}, 84},
		{"Pauri", "Pauri Garhwal, Uttarakhand, India", "Pauri Garhwal", "Uttarakhand", "town", 30.1486, 78.7745, []string{"Pauri Garhwal"}, 82},
		{"Lansdowne", "Pauri Garhwal, Uttarakhand, India", "Pauri Garhwal", "Uttarakhand", "town", 29.8377, 78.6871, []string{"Lansdowne Market"}, 76},
		{"Srinagar", "Pauri Garhwal, Uttarakhand, India", "Pauri Garhwal", "Uttarakhand", "town", 30.2224, 78.7834, []string{"Srinagar Garhwal"}, 80},
		{"Pithoragarh", "Pithoragarh, Uttarakhand, India", "Pithoragarh", "Uttarakhand", "town", 29.5829, 80.2182, []string{"Pithoragarh Bus Stand"}, 85},
		{"Ranikhet", "Almora, Uttarakhand, India", "Almora", "Uttarakhand", "town", 29.6434, 79.4322, []string{"Ranikhet Sadar Bazar"}, 82},
		{"Kausani", "Bageshwar, Uttarakhand, India", "Bageshwar", "Uttarakhand", "village", 29.8445, 79.6039, []string{"Kausani Tea Estate"}, 78},
		{"Garur", "Bageshwar, Uttarakhand, India", "Bageshwar", "Uttarakhand", "town", 29.8950, 79.6060, []string{"Garur Bazar", "Baijnath"}, 75},
		{"Baijnath", "Bageshwar, Uttarakhand, India", "Bageshwar", "Uttarakhand", "village", 29.9083, 79.6167, []string{"Baijnath Temple"}, 72},
		{"Kapkot", "Bageshwar, Uttarakhand, India", "Bageshwar", "Uttarakhand", "town", 29.9444, 79.9036, []string{"Kapkot Market"}, 74},
		{"Reema", "Bageshwar, Uttarakhand, India", "Bageshwar", "Uttarakhand", "village", 29.8330, 79.8000, []string{"Rima", "Reema Village"}, 65},
		{"Someshwar", "Almora, Uttarakhand, India", "Almora", "Uttarakhand", "town", 29.7820, 79.5960, []string{"Someshwar Market"}, 70},
		{"Bhimtal", "Nainital, Uttarakhand, India", "Nainital", "Uttarakhand", "town", 29.3461, 79.5519, []string{"Bhimtal Lake"}, 76},
		{"Bhowali", "Nainital, Uttarakhand, India", "Nainital", "Uttarakhand", "town", 29.3833, 79.5167, []string{"Bhowali Chauraha"}, 74},
		{"Ramnagar", "Nainital, Uttarakhand, India", "Nainital", "Uttarakhand", "town", 29.3948, 79.1265, []string{"Jim Corbett", "Corbett"}, 78},
		{"Rudrapur", "Udham Singh Nagar, Uttarakhand, India", "Udham Singh Nagar", "Uttarakhand", "city", 28.9875, 79.4141, []string{"Pantnagar", "SIDCUL Rudrapur"}, 84},
		{"Kashipur", "Udham Singh Nagar, Uttarakhand, India", "Udham Singh Nagar", "Uttarakhand", "city", 29.2104, 78.9619, nil, 76},
		{"Champawat", "Champawat, Uttarakhand, India", "Champawat", "Uttarakhand", "town", 29.3362, 80.0910, nil, 74},
		{"Lohaghat", "Champawat, Uttarakhand, India", "Champawat", "Uttarakhand", "town", 29.4060, 80.0910, nil, 70},
		{"Tanakpur", "Champawat, Uttarakhand, India", "Champawat", "Uttarakhand", "town", 29.0722, 80.1153, []string{"Tanakpur Bus Stand"}, 75},
		{"Rudraprayag", "Rudraprayag, Uttarakhand, India", "Rudraprayag", "Uttarakhand", "town", 30.2844, 78.9811, nil, 77},
		{"Karnaprayag", "Chamoli, Uttarakhand, India", "Chamoli", "Uttarakhand", "town", 30.2588, 79.2189, []string{"Karanprayag"}, 74},
		{"Gopeshwar", "Chamoli, Uttarakhand, India", "Chamoli", "Uttarakhand", "town", 30.4090, 79.3220, []string{"Chamoli"}, 73},
		{"Joshimath", "Chamoli, Uttarakhand, India", "Chamoli", "Uttarakhand", "town", 30.5506, 79.5660, []string{"Jyotirmath"}, 72},
		{"New Tehri", "Tehri Garhwal, Uttarakhand, India", "Tehri Garhwal", "Uttarakhand", "town", 30.3753, 78.4337, []string{"Tehri", "Tehri Dam"}, 74},
		{"Uttarkashi", "Uttarkashi, Uttarakhand, India", "Uttarkashi", "Uttarakhand", "town", 30.7268, 78.4354, nil, 74},
		{"Mussoorie", "Dehradun, Uttarakhand, India", "Dehradun", "Uttarakhand", "town", 30.4598, 78.0644, []string{"Mall Road Mussoorie"}, 78},
		{"Roorkee", "Haridwar, Uttarakhand, India", "Haridwar", "Uttarakhand", "city", 29.8543, 77.8880, []string{"IIT Roorkee"}, 80},
		{"Dwarahat", "Almora, Uttarakhand, India", "Almora", "Uttarakhand", "town", 29.7764, 79.4274, nil, 68},
		{"Berinag", "Pithoragarh, Uttarakhand, India", "Pithoragarh", "Uttarakhand", "town", 29.7760, 80.0560, nil, 66},
		{"Chaukori", "Pithoragarh, Uttarakhand, India", "Pithoragarh", "Uttarakhand", "village", 29.8390, 80.0250, []string{"Chakori"}, 64},
		{"Didihat", "Pithoragarh, Uttarakhand, India", "Pithoragarh", "Uttarakhand", "town", 29.8030, 80.2470, nil, 64},
		{"Dharchula", "Pithoragarh, Uttarakhand, India", "Pithoragarh", "Uttarakhand", "town", 29.8470, 80.5450, nil, 65},
		{"Munsiyari", "Pithoragarh, Uttarakhand, India", "Pithoragarh", "Uttarakhand", "town", 30.0668, 80.2375, []string{"Munsyari"}, 66},
		{"Mukteshwar", "Nainital, Uttarakhand, India", "Nainital", "Uttarakhand", "village", 29.4722, 79.6479, nil, 68},
		{"Kotabagh", "Nainital, Uttarakhand, India", "Nainital", "Uttarakhand", "village", 29.4000, 79.3167, nil, 62},
		{"Pantnagar", "Udham Singh Nagar, Uttarakhand, India", "Udham Singh Nagar", "Uttarakhand", "town", 29.0222, 79.4897, []string{"Pantnagar Airport", "GBPUAT"}, 72},
		{"Delhi", "Delhi NCR, India", "New Delhi", "Delhi", "city", 28.6139, 77.2090, []string{"New Delhi", "ISBT Kashmere Gate", "Anand Vihar", "NDLS"}, 95},
		{"Gurugram", "Haryana, India", "Gurugram", "Haryana", "city", 28.4595, 77.0266, []string{"Gurgaon"}, 82},
		{"Noida", "Uttar Pradesh, India", "Gautam Buddha Nagar", "Uttar Pradesh", "city", 28.5355, 77.3910, []string{"Greater Noida"}, 80},
		{"Moradabad", "Uttar Pradesh, India", "Moradabad", "Uttar Pradesh", "city", 28.8386, 78.7733, nil, 74},
		{"Bareilly", "Uttar Pradesh, India", "Bareilly", "Uttar Pradesh", "city", 28.3670, 79.4304, nil, 74},
	}

	docs := make([]*LocationDocument, 0, len(entries))
	for _, e := range entries {
		id := BuildLocationDocID(e.name)
		disp := e.name + ", " + e.subtitle
		docs = append(docs, &LocationDocument{
			ID:          id,
			PlaceID:     id,
			Name:        e.name,
			DisplayName: disp,
			Subtitle:    e.subtitle,
			Aliases:     e.aliases,
			State:       e.state,
			District:    e.district,
			Country:     "India",
			PlaceType:   e.placeType,
			Location:    &GeoPoint{Lat: e.lat, Lon: e.lon},
			Roles:       defaultRoles,
			Fields:      defaultFields,
			Popularity:  e.popularity,
			Sources:     []string{"curated"},
			UpdatedAt:   now,
		})
	}
	return docs
}
