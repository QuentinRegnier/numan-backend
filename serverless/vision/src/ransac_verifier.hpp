#pragma once

#include "orb_codec.hpp"

namespace numan::vision {

struct RANSACVerificationResult {
    int good_matches = 0;
    int inliers = 0;
    double inlier_ratio = 0.0;
    double homography_score = 0.0;
    bool homography_valid = false;
};

RANSACVerificationResult verify_geometric_ransac(
    const ORBFeatureBlob& query,
    const ORBFeatureBlob& candidate,
    double lowe_ratio = 0.75,
    double ransac_reproj_threshold = 5.0);

} // namespace numan::vision
