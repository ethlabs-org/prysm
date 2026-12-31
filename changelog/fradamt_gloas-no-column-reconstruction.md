### Changed

- From Gloas on, the node no longer reconstructs data columns: a payload's data is available once every sampled column is stored, and missing columns are requested from peers. The blob API still reconstructs blobs on request.
